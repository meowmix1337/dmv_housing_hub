// Package redfin ingests Redfin Data Center county-level monthly CSVs from
// the redfin_data_center/ S3 prefix. Three files are streamed through
// encoding/csv (hundreds of MB each, never buffered whole) and filtered to
// DMV counties on the fly:
//
//   - housing_market/monthly/all_counties.csv — all-residential aggregate
//   - property_types/monthly/all_counties.csv — per-property-type breakdown
//   - price_drops/monthly/all_counties.csv    — price-drop share (all residential)
//
// The prefix defaults to defaultBaseURL; set REDFIN_BASE_URL to point at a
// new location without a code change (see BaseURLEnv).
//
// Columns are resolved by header name. Percent columns ("(%)") are divided
// by 100 so downstream values keep the legacy fraction scale (0.985, not 98.5).
package redfin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/meowmix1337/dmv_housing_hub/go/internal/counties"
	httpclient "github.com/meowmix1337/dmv_housing_hub/go/internal/http"
	pkglog "github.com/meowmix1337/dmv_housing_hub/go/internal/log"
	"github.com/meowmix1337/dmv_housing_hub/go/internal/types"
)

const defaultBaseURL = "https://redfin-public-data.s3.us-west-2.amazonaws.com/redfin_data_center/"

const allResidentialSlug = "all_residential"

type columnSpec struct {
	name   string // CSV header, exact
	metric types.MetricId
	unit   types.Unit
	// pct marks a "(%)" column: value/100 restores the legacy fraction scale.
	pct bool
}

// File describes one Redfin CSV and the metric columns taken from it.
type File struct {
	Path string
	// PropertyTyped files carry a "PROPERTY TYPE" column mapped through
	// propertyTypeSlugs; otherwise every row is all-residential.
	PropertyTyped bool
	Columns       []columnSpec
}

// marketColumns is shared by housing_market and property_types, which have
// identical metric headers. Legacy column → new column per Redfin's
// methodology "Legacy Column Reference", except SOLD_ABOVE_LIST: the table
// maps it to "SHARE SOLD ABOVE ORIGINAL LIST (%)", but "SHARE SOLD ABOVE
// LIST (%)" matches the previously ingested values far more closely.
var marketColumns = []columnSpec{
	{"MEDIAN SALE PRICE NSA ($)", types.MetricMedianSalePrice, types.UnitUSD, false},                  // MEDIAN_SALE_PRICE
	{"MEDIAN NEW LISTING PRICE ($)", types.MetricMedianListPrice, types.UnitUSD, false},               // MEDIAN_LIST_PRICE
	{"MEDIAN SALE PRICE PER SQ.FT. ($)", types.MetricMedianPricePerSqft, types.UnitUSDPerSqft, false}, // MEDIAN_PPSF
	{"HOMES SOLD", types.MetricHomesSold, types.UnitCount, false},                                     // HOMES_SOLD
	{"NEW LISTINGS", types.MetricNewListings, types.UnitCount, false},                                 // NEW_LISTINGS
	{"INVENTORY", types.MetricActiveListings, types.UnitCount, false},                                 // INVENTORY
	{"MONTHS OF SUPPLY", types.MetricMonthsSupply, types.UnitMonths, false},                           // MONTHS_OF_SUPPLY
	{"MEDIAN DAYS ON MARKET (DAYS)", types.MetricDaysOnMarket, types.UnitDays, false},                 // MEDIAN_DOM
	{"AVERAGE SALE TO LIST RATIO (%)", types.MetricSaleToListRatio, types.UnitRatio, true},            // AVG_SALE_TO_LIST
	{"SHARE SOLD ABOVE LIST (%)", types.MetricPctSoldAboveList, types.UnitPercent, true},              // SOLD_ABOVE_LIST
}

// Files lists the CSVs Fetch downloads, in emission order.
var Files = []File{
	{Path: "housing_market/monthly/all_counties.csv", Columns: marketColumns},
	{Path: "property_types/monthly/all_counties.csv", PropertyTyped: true, Columns: marketColumns},
	{Path: "price_drops/monthly/all_counties.csv", Columns: []columnSpec{
		// Legacy PRICE_DROPS was the share of active listings with a drop;
		// the new "PRICE DROPS" column is a count.
		{"PERCENT ACTIVE WITH PRICE DROPS (%)", types.MetricPctPriceDrops, types.UnitPercent, true},
	}},
}

var propertyTypeSlugs = map[string]string{
	"Single Family Residential": "single_family",
	"Condo/Co-op":               "condo",
	"Townhouse":                 "townhouse",
	"Multi-Family (2-4 Units)":  "multi_family",
}

var dmvStateCodes = map[string]struct{}{"DC": {}, "MD": {}, "VA": {}}

// BuildFipsIndex keys lookups by "STATE_CODE:lowercase-county-name" to avoid
// VA/MD collisions on shared names (Montgomery, Frederick). Also adds the
// Redfin alias for Baltimore city, which ships as "Baltimore City County".
func BuildFipsIndex() map[string]string {
	m := make(map[string]string, len(counties.All())*2)
	add := func(state, name, fips string) {
		m[state+":"+strings.ToLower(name)] = fips
	}
	for _, c := range counties.All() {
		state := jurisdictionToStateCode(c.StateFips)
		add(state, c.Name, c.FIPS)
		if strings.HasSuffix(strings.ToLower(c.Name), " city") {
			add(state, c.Name[:len(c.Name)-len(" city")], c.FIPS)
		}
	}
	add("MD", "Baltimore City County", "24510")
	return m
}

func jurisdictionToStateCode(stateFips string) string {
	switch stateFips {
	case "11":
		return "DC"
	case "24":
		return "MD"
	case "51":
		return "VA"
	}
	return ""
}

// fileAttempts bounds downloads of one file. httpclient.Client.Do retries
// only until response headers arrive; a body that fails mid-stream (reset,
// timeout, truncation) surfaces here, and with ~875 MB read per run that
// is worth a restart of the affected file.
const fileAttempts = 3

const defaultRetryDelay = 5 * time.Second

// errMalformed marks deterministic content errors that a re-download
// cannot fix.
var errMalformed = errors.New("malformed redfin csv")

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

type Source struct {
	client     *httpclient.Client
	logger     *slog.Logger
	baseURL    string        // override for tests
	retryDelay time.Duration // base backoff between file attempts; tests shrink it
}

// BaseURLEnv names the environment variable that overrides defaultBaseURL.
// The Ingest workflow fills it from the GitHub Actions variable of the same
// name, so a moved prefix is fixed by editing the variable and re-running.
const BaseURLEnv = "REDFIN_BASE_URL"

// New builds a Source whose base URL comes from REDFIN_BASE_URL when set,
// else defaultBaseURL. An invalid override is an error rather than a silent
// fallback, so a typo in the variable fails the run visibly.
func New(client *httpclient.Client) (*Source, error) {
	base, err := resolveBaseURL(os.Getenv(BaseURLEnv))
	if err != nil {
		return nil, err
	}
	return &Source{client: client, logger: pkglog.Default(), baseURL: base, retryDelay: defaultRetryDelay}, nil
}

// resolveBaseURL returns defaultBaseURL for an empty (or blank) value;
// otherwise it requires an absolute http(s) URL and appends a trailing "/"
// so file paths join onto it.
func resolveBaseURL(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return defaultBaseURL, nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s=%q: want an absolute http(s) URL", BaseURLEnv, v)
	}
	if !strings.HasSuffix(v, "/") {
		v += "/"
	}
	return v, nil
}

// BaseURL reports the prefix files are fetched from.
func (s *Source) BaseURL() string { return s.baseURL }

// SetBaseURL overrides the redfin_data_center/ prefix (tests). Must end in "/".
func (s *Source) SetBaseURL(u string) { s.baseURL = u }

func (s *Source) Name() string           { return "redfin" }
func (s *Source) Cadence() types.Cadence { return types.CadenceWeekly }

// SetLogger overrides the package-default logger. Used by cmd/ingest-all
// to inject a per-source attribute on every record.
func (s *Source) SetLogger(l *slog.Logger) {
	if l != nil {
		s.logger = l
	}
}

func (s *Source) Fetch(ctx context.Context) ([]types.Observation, error) {
	fipsIndex := BuildFipsIndex()
	s.logger.Info("redfin: base url", "base_url", s.baseURL, "default", s.baseURL == defaultBaseURL)
	var out []types.Observation
	for _, f := range Files {
		obs, err := s.fetchFile(ctx, f, fipsIndex)
		if err != nil {
			return nil, err
		}
		out = append(out, obs...)
	}
	s.logger.Info("redfin: pipeline complete", "observations", len(out))
	return out, nil
}

// fetchFile downloads and parses one file, restarting it from scratch (and
// discarding partial observations) on transient failures.
func (s *Source) fetchFile(ctx context.Context, f File, fipsIndex map[string]string) ([]types.Observation, error) {
	for attempt := 1; ; attempt++ {
		obs, err := s.fetchFileOnce(ctx, f, fipsIndex)
		if err == nil {
			return obs, nil
		}
		if attempt == fileAttempts || !retryable(ctx, err) {
			return nil, err
		}
		delay := s.retryDelay * time.Duration(attempt)
		s.logger.Warn("redfin: file attempt failed; retrying",
			"file", f.Path, "attempt", attempt, "max_attempts", fileAttempts, "delay", delay, "err", err)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("redfin %s: %w", f.Path, ctx.Err())
		case <-t.C:
		}
	}
}

// retryable reports whether a fetchFileOnce error may clear on a fresh
// download: not an HTTP status the client already gave up on, not a
// content/schema error, and not a cancelled context.
func retryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var he *httpclient.HTTPError
	if errors.As(err, &he) || errors.Is(err, errMalformed) {
		return false
	}
	var pe *csv.ParseError
	return !errors.As(err, &pe)
}

func (s *Source) fetchFileOnce(ctx context.Context, f File, fipsIndex map[string]string) ([]types.Observation, error) {
	url := s.baseURL + f.Path
	s.logger.Info("redfin: fetching", "url", url)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("new redfin request %s: %w", f.Path, err)
	}
	resp, err := s.client.Do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("redfin download %s: %w", f.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	obs, err := ParseStream(resp.Body, f, fipsIndex, s.logger)
	if err != nil {
		return nil, fmt.Errorf("redfin %s: %w", f.Path, err)
	}
	return obs, nil
}

// ParseStream reads one Redfin Data Center CSV from r, keeps monthly county
// rows for DMV counties, and emits one observation per non-NA mapped cell.
// Exported for unit tests so they don't need HTTP plumbing.
func ParseStream(r io.Reader, f File, fipsIndex map[string]string, logger *slog.Logger) ([]types.Observation, error) {
	if logger == nil {
		logger = pkglog.Default()
	}
	cr := csv.NewReader(stripBOM(r))
	cr.ReuseRecord = true

	header, err := cr.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("empty stream")
		}
		return nil, fmt.Errorf("read header: %w", err)
	}
	idx := make(map[string]int, len(header))
	for i, h := range header {
		idx[strings.TrimSpace(h)] = i
	}
	mustCol := func(name string) (int, error) {
		i, ok := idx[name]
		if !ok {
			return -1, fmt.Errorf("%w: missing required column %q", errMalformed, name)
		}
		return i, nil
	}
	colFrequency, err := mustCol("FREQUENCY")
	if err != nil {
		return nil, err
	}
	colPeriodEnd, err := mustCol("PERIOD END")
	if err != nil {
		return nil, err
	}
	colRegionType, err := mustCol("REGION TYPE")
	if err != nil {
		return nil, err
	}
	colRegion, err := mustCol("REGION NAME")
	if err != nil {
		return nil, err
	}
	colPropertyType := -1
	if f.PropertyTyped {
		if colPropertyType, err = mustCol("PROPERTY TYPE"); err != nil {
			return nil, err
		}
	}

	type metricCol struct {
		col  int
		spec columnSpec
	}
	metricCols := make([]metricCol, 0, len(f.Columns))
	for _, cs := range f.Columns {
		i, ok := idx[cs.name]
		if !ok {
			logger.Warn("redfin: metric column missing; skipped", "file", f.Path, "column", cs.name)
			continue
		}
		metricCols = append(metricCols, metricCol{col: i, spec: cs})
	}

	out := make([]types.Observation, 0, 1<<14)
	rowsRead := 0
	unparseable := 0
	unrecognized := map[string]int{}

	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read row %d: %w", rowsRead+1, err)
		}
		rowsRead++

		// Region names end in ", XX"; cheapest filter, so check it first.
		region := rec[colRegion]
		if len(region) < 4 || region[len(region)-4:len(region)-2] != ", " {
			continue
		}
		stateCode := region[len(region)-2:]
		if _, ok := dmvStateCodes[stateCode]; !ok {
			continue
		}
		if rec[colRegionType] != "County" || rec[colFrequency] != "Monthly" {
			continue
		}
		fips, ok := fipsIndex[stateCode+":"+strings.ToLower(region[:len(region)-4])]
		if !ok {
			logger.Debug("redfin: county not in DMV area; skipping", "region", region)
			continue
		}
		slug := allResidentialSlug
		if f.PropertyTyped {
			pt := rec[colPropertyType]
			if slug, ok = propertyTypeSlugs[pt]; !ok {
				unrecognized[pt]++
				continue
			}
		}
		periodEnd := rec[colPeriodEnd]
		if periodEnd == "" {
			continue
		}

		series := "redfin:county:" + slug
		for _, mc := range metricCols {
			raw := strings.TrimSpace(rec[mc.col])
			if raw == "" || raw == "NA" {
				continue
			}
			val, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				unparseable++
				continue
			}
			if mc.spec.pct {
				val = pctToFraction(val)
			}
			out = append(out, types.Observation{
				Source:     "redfin",
				Series:     series,
				FIPS:       fips,
				Metric:     mc.spec.metric,
				ObservedAt: periodEnd,
				Value:      val,
				Unit:       mc.spec.unit,
			})
		}
	}
	for pt, n := range unrecognized {
		logger.Warn("redfin: unrecognized property type; skipped", "file", f.Path, "property_type", pt, "count", n)
	}
	if unparseable > 0 {
		logger.Warn("redfin: unparseable numeric cells; skipped", "file", f.Path, "count", unparseable)
	}
	logger.Info("redfin: file parsed", "file", f.Path, "rows_read", rowsRead, "observations", len(out))
	return out, nil
}

// stripBOM drops a leading UTF-8 byte-order mark. encoding/csv would read
// `\uFEFF"LAST UPDATED"` as a bare quote in an unquoted field and fail on
// the header, so it must go before the csv.Reader sees the stream.
func stripBOM(r io.Reader) io.Reader {
	br := bufio.NewReader(r)
	if b, err := br.Peek(len(utf8BOM)); err == nil && bytes.Equal(b, utf8BOM) {
		_, _ = br.Discard(len(utf8BOM))
	}
	return br
}

// pctToFraction converts 98.46 → 0.9846. Rounding to 1e-8 yields the double
// nearest the decimal result, so JSON prints 0.9846 rather than 0.9846000000000001;
// inputs carry at most 2 decimals, so no precision is lost.
func pctToFraction(v float64) float64 {
	return math.Round(v*1e6) / 1e8
}
