package redfin

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	httpclient "github.com/meowmix1337/dmv_housing_hub/go/internal/http"
	"github.com/meowmix1337/dmv_housing_hub/go/internal/types"
)

func TestBuildFipsIndex(t *testing.T) {
	idx := BuildFipsIndex()
	cases := []struct {
		key, want string
	}{
		{"DC:district of columbia", "11001"},
		{"VA:alexandria city", "51510"},
		{"VA:alexandria", "51510"},
		{"VA:falls church", "51610"},
		{"VA:manassas park", "51685"},
		{"MD:frederick county", "24021"},
		{"MD:baltimore city county", "24510"},
		{"MD:baltimore city", "24510"},
	}
	for _, c := range cases {
		got := idx[c.key]
		if got != c.want {
			t.Errorf("idx[%q]=%q want %q", c.key, got, c.want)
		}
	}
	// VA has no Frederick County in DMV — the state-prefix scheme should
	// keep MD's entry from leaking across.
	if v := idx["VA:frederick county"]; v != "" {
		t.Errorf("VA:frederick county should be absent, got %q", v)
	}
}

// fixtures maps each Redfin path to its testdata file.
var fixtures = map[string]string{
	"housing_market/monthly/all_counties.csv": "housing_market_sample.csv",
	"property_types/monthly/all_counties.csv": "property_types_sample.csv",
	"price_drops/monthly/all_counties.csv":    "price_drops_sample.csv",
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(body)
}

func parseFile(t *testing.T, f File) []types.Observation {
	t.Helper()
	obs, err := ParseStream(strings.NewReader(loadFixture(t, fixtures[f.Path])), f, BuildFipsIndex(), nil)
	if err != nil {
		t.Fatalf("ParseStream(%s): %v", f.Path, err)
	}
	return obs
}

// find returns the single observation matching fips/series/metric.
func find(t *testing.T, obs []types.Observation, fips, series string, m types.MetricId) types.Observation {
	t.Helper()
	var hits []types.Observation
	for _, o := range obs {
		if o.FIPS == fips && o.Series == series && o.Metric == m {
			hits = append(hits, o)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("%s/%s/%s: got %d observations want 1", fips, series, m, len(hits))
	}
	return hits[0]
}

func TestParseHousingMarket(t *testing.T) {
	obs := parseFile(t, Files[0])
	// DC, Baltimore City County, Alexandria: 10 metrics each; Howard: 8
	// (PPSF and months of supply are NA). Frederick County VA, LA, Bigsby,
	// the Weekly row and the Metro row are all filtered.
	if got, want := len(obs), 38; got != want {
		t.Fatalf("count: got %d want %d", got, want)
	}
	byFips := map[string]int{}
	for _, o := range obs {
		byFips[o.FIPS]++
		if o.Source != "redfin" || o.Series != "redfin:county:all_residential" {
			t.Errorf("source/series: %q %q", o.Source, o.Series)
		}
		if o.ObservedAt != "2026-11-30" {
			t.Errorf("observedAt: %q", o.ObservedAt)
		}
	}
	if byFips["24021"] != 0 {
		t.Errorf("MD Frederick should not appear from a VA region")
	}
	for fips, want := range map[string]int{"11001": 10, "24510": 10, "24027": 8, "51510": 10} {
		if byFips[fips] != want {
			t.Errorf("fips %s: got %d obs want %d", fips, byFips[fips], want)
		}
	}

	const s = "redfin:county:all_residential"
	checks := []struct {
		metric types.MetricId
		want   float64
		unit   types.Unit
	}{
		{types.MetricMedianSalePrice, 675000, types.UnitUSD},
		{types.MetricMedianListPrice, 699900, types.UnitUSD},
		{types.MetricMedianPricePerSqft, 555.5, types.UnitUSDPerSqft},
		{types.MetricHomesSold, 350, types.UnitCount},
		{types.MetricNewListings, 500, types.UnitCount},
		{types.MetricActiveListings, 600, types.UnitCount}, // INVENTORY, not ACTIVE LISTINGS (700)
		{types.MetricMonthsSupply, 1.7, types.UnitMonths},
		{types.MetricDaysOnMarket, 42, types.UnitDays},
		{types.MetricSaleToListRatio, 0.985, types.UnitRatio},   // 98.5% → fraction
		{types.MetricPctSoldAboveList, 0.18, types.UnitPercent}, // SHARE SOLD ABOVE LIST, not ORIGINAL (15.2)
	}
	for _, c := range checks {
		o := find(t, obs, "11001", s, c.metric)
		if o.Value != c.want || o.Unit != c.unit {
			t.Errorf("DC %s: got %v %s want %v %s", c.metric, o.Value, o.Unit, c.want, c.unit)
		}
	}
}

func TestParsePropertyTypes(t *testing.T) {
	obs := parseFile(t, Files[1])
	// 4 recognized DMV rows × 10 metrics. "Apartment Complex" and the
	// Frederick County VA row are dropped.
	if got, want := len(obs), 40; got != want {
		t.Fatalf("count: got %d want %d", got, want)
	}
	series := map[string]bool{}
	for _, o := range obs {
		series[o.Series] = true
	}
	for _, want := range []string{
		"redfin:county:single_family",
		"redfin:county:condo",
		"redfin:county:townhouse",
		"redfin:county:multi_family",
	} {
		if !series[want] {
			t.Errorf("missing series %q", want)
		}
	}
	if series["redfin:county:all_residential"] {
		t.Errorf("property_types must not emit all_residential")
	}
	if o := find(t, obs, "11001", "redfin:county:condo", types.MetricActiveListings); o.Value != 350 {
		t.Errorf("DC condo active listings: got %v want 350", o.Value)
	}
	if o := find(t, obs, "51510", "redfin:county:multi_family", types.MetricMedianSalePrice); o.Value != 900000 {
		t.Errorf("Alexandria multi-family median sale price: got %v", o.Value)
	}
}

func TestParsePriceDrops(t *testing.T) {
	obs := parseFile(t, Files[2])
	// Montgomery's share is NA; LA is out of area.
	if len(obs) != 1 {
		t.Fatalf("count: got %d want 1", len(obs))
	}
	o := obs[0]
	if o.FIPS != "11001" || o.Metric != types.MetricPctPriceDrops || o.Value != 0.0899 ||
		o.Unit != types.UnitPercent || o.Series != "redfin:county:all_residential" {
		t.Errorf("got %+v", o)
	}
}

func TestParseStreamMissingColumn(t *testing.T) {
	body := "\"FREQUENCY\",\"PERIOD END\",\"REGION NAME\"\n"
	_, err := ParseStream(strings.NewReader(body), Files[0], BuildFipsIndex(), nil)
	if err == nil || !strings.Contains(err.Error(), "REGION TYPE") {
		t.Fatalf("want missing REGION TYPE error, got %v", err)
	}
}

func TestPctToFraction(t *testing.T) {
	cases := map[float64]float64{98.46: 0.9846, 101.19: 1.0119, 28.53: 0.2853, 8.99: 0.0899, 100: 1}
	for in, want := range cases {
		if got := pctToFraction(in); got != want {
			t.Errorf("pctToFraction(%v) = %v want %v", in, got, want)
		}
	}
}

func TestFetchAgainstFakeServer(t *testing.T) {
	bodies := map[string]string{}
	for path, name := range fixtures {
		bodies["/"+path] = loadFixture(t, name)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/csv")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	src := mustNew(t, httpclient.New(httpclient.Options{Timeout: 5 * time.Second}))
	src.SetBaseURL(srv.URL + "/")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	obs, err := src.Fetch(ctx)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got, want := len(obs), 38+40+1; got != want {
		t.Fatalf("want %d from fake server, got %d", want, got)
	}
	if obs[0].ObservedAt != "2026-11-30" {
		t.Errorf("observedAt: got %q", obs[0].ObservedAt)
	}
	if obs[0].Metric != types.MetricMedianSalePrice {
		t.Errorf("first metric: got %q want median_sale_price", obs[0].Metric)
	}
}

func TestFetchFailsOnMissingFile(t *testing.T) {
	var hits countingHits
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.inc(r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	src := mustNew(t, httpclient.New(httpclient.Options{Timeout: 5 * time.Second, MaxRetries: 1}))
	src.SetBaseURL(srv.URL + "/")
	src.retryDelay = time.Millisecond
	if _, err := src.Fetch(context.Background()); err == nil {
		t.Fatal("want error on 403")
	}
	// 403 is a *HTTPError: no file-level retry on top of the client's.
	if n := hits.get("/housing_market/monthly/all_counties.csv"); n != 1 {
		t.Errorf("403 requests: got %d want 1", n)
	}
}

func TestParseStreamStripsBOM(t *testing.T) {
	body := "\uFEFF" + loadFixture(t, fixtures[Files[2].Path])
	if !strings.HasPrefix(body, "\xEF\xBB\xBF\"LAST UPDATED\"") {
		t.Fatal("fixture is not BOM-prefixed")
	}
	obs, err := ParseStream(strings.NewReader(body), Files[2], BuildFipsIndex(), nil)
	if err != nil {
		t.Fatalf("ParseStream with BOM: %v", err)
	}
	if len(obs) != 1 || obs[0].Value != 0.0899 {
		t.Errorf("got %+v", obs)
	}
}

func TestParseStreamMissingMetricColumnWarns(t *testing.T) {
	const col = "PERCENT ACTIVE WITH PRICE DROPS (%)"
	body := strings.Replace(loadFixture(t, fixtures[Files[2].Path]), col, "SOMETHING ELSE (%)", 1)
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	obs, err := ParseStream(strings.NewReader(body), Files[2], BuildFipsIndex(), logger)
	if err != nil {
		t.Fatalf("missing metric column must not fail the file: %v", err)
	}
	if len(obs) != 0 {
		t.Errorf("got %d observations want 0", len(obs))
	}
	logged := buf.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "metric column missing") ||
		!strings.Contains(logged, col) {
		t.Errorf("want WARN naming %q, got log:\n%s", col, logged)
	}
}

type countingHits struct {
	mu sync.Mutex
	n  map[string]int
}

// inc records a request and returns its 1-based ordinal for that path.
func (c *countingHits) inc(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[path]++
	return c.n[path]
}

func (c *countingHits) get(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[path]
}

// writeTruncated hijacks the connection, advertises the full Content-Length,
// sends only the first cut bytes and closes: the client sees a 200 and then
// io.ErrUnexpectedEOF mid-body.
func writeTruncated(t *testing.T, w http.ResponseWriter, body string, cut int) {
	t.Helper()
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Type: text/csv\r\nContent-Length: %d\r\n\r\n%s", len(body), body[:cut])
	_ = rw.Flush()
}

func TestFetchRetriesTruncatedBody(t *testing.T) {
	const target = "/housing_market/monthly/all_counties.csv"
	full := loadFixture(t, fixtures[strings.TrimPrefix(target, "/")])
	// Cut points: inside a quoted string cell, and inside a bare numeric cell.
	quoted := strings.Index(full, "Baltimore City") + 4
	numeric := strings.Index(full, "675000") + 3
	for name, cut := range map[string]int{"mid-quoted": quoted, "mid-numeric": numeric} {
		t.Run(name, func(t *testing.T) {
			var hits countingHits
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := hits.inc(r.URL.Path)
				if r.URL.Path == target && n == 1 {
					writeTruncated(t, w, full, cut)
					return
				}
				body, ok := fixtures[strings.TrimPrefix(r.URL.Path, "/")]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(loadFixture(t, body)))
			}))
			defer srv.Close()

			var logBuf bytes.Buffer
			src := mustNew(t, httpclient.New(httpclient.Options{Timeout: 5 * time.Second}))
			src.SetBaseURL(srv.URL + "/")
			src.SetLogger(slog.New(slog.NewTextHandler(&logBuf, nil)))
			src.retryDelay = time.Millisecond

			obs, err := src.Fetch(context.Background())
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			// Partial rows from the truncated attempt must be discarded.
			if got, want := len(obs), 38+40+1; got != want {
				t.Errorf("observations: got %d want %d", got, want)
			}
			if n := hits.get(target); n != 2 {
				t.Errorf("requests for %s: got %d want 2", target, n)
			}
			if c := strings.Count(logBuf.String(), "file attempt failed; retrying"); c != 1 {
				t.Errorf("retry warnings: got %d want 1\n%s", c, logBuf.String())
			}
		})
	}
}

func TestFetchGivesUpAfterMaxAttempts(t *testing.T) {
	const target = "/housing_market/monthly/all_counties.csv"
	full := loadFixture(t, fixtures[strings.TrimPrefix(target, "/")])
	var hits countingHits
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.inc(r.URL.Path)
		writeTruncated(t, w, full, len(full)/2)
	}))
	defer srv.Close()

	src := mustNew(t, httpclient.New(httpclient.Options{Timeout: 5 * time.Second}))
	src.SetBaseURL(srv.URL + "/")
	src.retryDelay = time.Millisecond
	if _, err := src.Fetch(context.Background()); err == nil {
		t.Fatal("want error after exhausting attempts")
	}
	if n := hits.get(target); n != fileAttempts {
		t.Errorf("requests: got %d want %d", n, fileAttempts)
	}
}

func TestFetchDoesNotRetryMalformedCSV(t *testing.T) {
	var hits countingHits
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.inc(r.URL.Path)
		_, _ = w.Write([]byte("\"FREQUENCY\",\"PERIOD END\",\"REGION NAME\"\n"))
	}))
	defer srv.Close()

	src := mustNew(t, httpclient.New(httpclient.Options{Timeout: 5 * time.Second}))
	src.SetBaseURL(srv.URL + "/")
	src.retryDelay = time.Millisecond
	if _, err := src.Fetch(context.Background()); err == nil {
		t.Fatal("want missing-column error")
	}
	if n := hits.get("/housing_market/monthly/all_counties.csv"); n != 1 {
		t.Errorf("requests: got %d want 1 (schema errors are not retried)", n)
	}
}

func mustNew(t *testing.T, c *httpclient.Client) *Source {
	t.Helper()
	src, err := New(c)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return src
}

func TestNewBaseURLFromEnv(t *testing.T) {
	cases := []struct {
		name, env, want string
		wantErr         bool
	}{
		{"unset uses default", "", defaultBaseURL, false},
		{"blank uses default", "   ", defaultBaseURL, false},
		{"override kept", "https://example.com/data/", "https://example.com/data/", false},
		{"trailing slash added", "https://example.com/data", "https://example.com/data/", false},
		{"whitespace trimmed", " https://example.com/x/ ", "https://example.com/x/", false},
		{"relative rejected", "redfin_data_center/", "", true},
		{"scheme rejected", "ftp://example.com/", "", true},
		{"no host rejected", "https:///path/", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(BaseURLEnv, tc.env)
			src, err := New(httpclient.New(httpclient.Options{}))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), BaseURLEnv) {
					t.Fatalf("err = %v, want error naming %s", err, BaseURLEnv)
				}
				return
			}
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := src.BaseURL(); got != tc.want {
				t.Fatalf("BaseURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchUsesEnvBaseURL(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Setenv(BaseURLEnv, srv.URL+"/moved/prefix")
	src := mustNew(t, httpclient.New(httpclient.Options{Timeout: 5 * time.Second, MaxRetries: 1}))
	if _, err := src.Fetch(context.Background()); err == nil {
		t.Fatal("Fetch: want error from 404")
	}
	if len(paths) == 0 || paths[0] != "/moved/prefix/"+Files[0].Path {
		t.Fatalf("requested %v, want first path /moved/prefix/%s", paths, Files[0].Path)
	}
}
