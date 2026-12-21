package radar

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"

	"testing"
	"time"

	"context"
	"github.com/jefflaplante/aegis-plugin-sdk/plugintest"

	"github.com/jefflaplante/aegis-plugin-sdk/protocol"
)

// fakeNOAA stands in for radar.weather.gov and api.weather.gov: a RIDGE
// with one loop GIF whose mtime moves, and two stations, one of which
// has stopped reporting.
func fakeNOAA(t *testing.T, ridgeMtime time.Time) (ridge, api string) {
	t.Helper()
	ridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ridge/standard/KATX_loop.gif" && r.Method == http.MethodHead {
			w.Header().Set("Last-Modified", ridgeMtime.UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/ridge/standard/NOPE_loop.gif" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ridgeSrv.Close)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/geo+json")
		switch r.URL.Path {
		case "/stations/KAWO/observations/latest":
			qty := func(v any, unit string) string {
				m := map[string]any{"unitCode": unit}
				if v != nil {
					m["value"] = v
				}
				b, _ := json.Marshal(m)
				return string(b)
			}
			// C to F conversion check: 10C = 50F; km/h to mph: 18.52 -> 11.5.
			fmt.Fprintf(w, `{"properties":{"timestamp":"2026-12-19T17:40:00Z","textDescription":"Cloudy",
				"temperature":%s,"dewpoint":%s,"relativeHumidity":%s,"windSpeed":%s,"windGust":%s,
				"windDirection":%s,"barometricPressure":%s,"visibility":%s,"precipLastHour":%s}}`,
				qty(10.0, "wmoUnit:degC"), qty(9.0, "wmoUnit:degC"), qty(95, "wmoUnit:percent"),
				qty(18.52, "wmoUnit:km_h-1"), qty(nil, "wmoUnit:km_h-1"),
				qty(150, "wmoUnit:degree_(angle)"), qty(101500, "wmoUnit:Pa"),
				qty(16090, "wmoUnit:m"), qty(2.54, "wmoUnit:mm"))
		case "/stations/KBVS/observations/latest":
			// A station that no longer reports: a payload with no timestamp.
			fmt.Fprint(w, `{"properties":{}}`)
		case "/stations/KAWO":
			fmt.Fprint(w, `{"properties":{"name":"Arlington Municipal Airport"}}`)
		case "/stations/KBVS":
			fmt.Fprint(w, `{"properties":{"name":"Skagit Regional Airport"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(apiSrv.Close)
	return ridgeSrv.URL, apiSrv.URL
}

// testEnv points the plugin at fakes and a private state directory, and
// builds the binary the way the gateway runs it. The gateway child gets
// the variables through the entry's env (the plugintest gateway passes
// a small environment); the in-process plugin reads them from the test
// process, which t.Setenv sets.
func testEnv(t *testing.T, ridgeMtime time.Time) (*plugintest.Gateway, string) {
	t.Helper()
	ridge, api := fakeNOAA(t, ridgeMtime)
	dir := t.TempDir()
	t.Setenv("RADAR_DIR", dir)
	t.Setenv("RADAR_RIDGE_BASE", ridge+"/ridge/standard/")
	t.Setenv("RADAR_API_BASE", api+"/")
	bin := plugintest.Build(t, "./cmd/radar")
	g := &plugintest.Gateway{
		Path: bin,
		Name: "radar",
		Env: map[string]string{
			"RADAR_DIR":        dir,
			"RADAR_RIDGE_BASE": ridge + "/ridge/standard/",
			"RADAR_API_BASE":   api + "/",
		},
	}
	return g, dir
}

func TestManifestChecks(t *testing.T) {
	g, _ := testEnv(t, time.Now())
	m, err := g.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "radar" || m.Protocol != protocol.Version {
		t.Errorf("manifest name %q protocol %d", m.Name, m.Protocol)
	}
	if len(m.Tools) == 0 || len(m.Views) == 0 {
		t.Errorf("manifest has %d tools %d views", len(m.Tools), len(m.Views))
	}
}

func TestFetchStatusSetStation(t *testing.T) {
	mtime := time.Now().Add(-4 * time.Minute)
	g, dir := testEnv(t, mtime)

	// Fetch with no state yet: all tools answer, the state file lands.
	res, err := g.Agent("fetch", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("fetch said: %s", res.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatalf("no state file: %v", err)
	}

	// The fetched state: KAWO converted (50F, 11.5mph, SSE, 29.92 inHg).
	res, err = g.Agent("status", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("status said: %s", res.Error)
	}
	type oneObs struct {
		Station string   `json:"station"`
		TempF   *float64 `json:"temp_f"`
		WindMPH *float64 `json:"wind_mph"`
		Err     string   `json:"err"`
	}
	var st struct {
		RadarID string `json:"radar_id"`
		Images  struct {
			URL      string `json:"url"`
			Modified string `json:"modified"`
		} `json:"images"`
		Obss []oneObs `json:"obs"`
	}
	if err := json.Unmarshal(res.Data, &st); err != nil {
		t.Fatal(err)
	}
	if st.RadarID != "KATX" || st.Images.URL == "" {
		t.Errorf("radar %q image %q", st.RadarID, st.Images.URL)
	}
	var kawo *oneObs
	for i := range st.Obss {
		if st.Obss[i].Station == "KAWO" {
			kawo = &st.Obss[i]
		}
	}
	if kawo == nil || kawo.TempF == nil {
		t.Fatalf("no KAWO observation: %+v", st.Obss)
	}
	if got := *kawo.TempF; got != 50.0 {
		t.Errorf("KAWO temp %v, want 50.0 (10 degC)", got)
	}
	if kawo.WindMPH == nil || *kawo.WindMPH < 11.4 || *kawo.WindMPH > 11.6 {
		t.Errorf("KAWO wind %v, want about 11.5 mph (18.52 km/h)", kawo.WindMPH)
	}
	// KBVS reports nothing: an error line, not a zero.
	var kbvs *oneObs
	for i := range st.Obss {
		if st.Obss[i].Station == "KBVS" {
			kbvs = &st.Obss[i]
		}
	}
	if kbvs == nil || kbvs.Err == "" {
		t.Errorf("KBVS should carry an error line: %+v", st.Obss)
	}

	// Set the radar site: the state moves and a fetch follows.
	res, err = g.Agent("set_station", map[string]any{"station": "KLGX", "asos": "KPAE,kbvs"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("set_station said: %s", res.Error)
	}
	var st2 struct {
		RadarID  string   `json:"radar_id"`
		Stations []string `json:"stations"`
	}
	if err := json.Unmarshal(res.Data, &st2); err != nil {
		t.Fatal(err)
	}
	if st2.RadarID != "KLGX" {
		t.Errorf("radar %q, want KLGX", st2.RadarID)
	}
	if len(st2.Stations) != 2 || st2.Stations[0] != "KPAE" || st2.Stations[1] != "KBVS" {
		t.Errorf("stations %v", st2.Stations)
	}

	// A bad ID is refused, not a crash.
	res, err = g.Agent("set_station", map[string]any{"station": "nope!"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Error == "" {
		t.Errorf("bad ID answered ok %v error %q", res.OK, res.Error)
	}
}

func TestTimerRound(t *testing.T) {
	g, _ := testEnv(t, time.Now())
	// First tick: no state, so it fetches and asks for the next round
	// within the cycle.
	res, err := g.Tick("tick")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("tick said: %s", res.Error)
	}
	if res.NextTickSeconds <= 0 || res.NextTickSeconds > 330 {
		t.Errorf("next tick %v, want within the cycle", res.NextTickSeconds)
	}
}

func TestViewsDraw(t *testing.T) {
	g, _ := testEnv(t, time.Now())
	// Fetch once, so the views draw from cache.
	res, err := g.Agent("fetch", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("fetch said: %s", res.Error)
	}
	radar := NewPlugin(context.Background(), "")
	for _, v := range radar.Views {
		args := map[string]any{}
		res := plugintest.Draw(t, radar, v.Name, args, plugintest.Gateways["rich"]...)
		if res.OK != true {
			t.Errorf("view %s: %v", v.Name, res.Error)
		}
		// And the same for a legacy gateway.
		plugintest.Draw(t, radar, v.Name, args)
	}
	plugintest.CheckPlugin(t, radar)
}

func TestLoopSceneStable(t *testing.T) {
	g, _ := testEnv(t, time.Now())
	_ = g
	radar := NewPlugin(context.Background(), "")
	// Fetch once, then draw twice from one state: the scene must be
	// identical, so the gateway does not refetch the picture on a redraw.
	res, err := g.Agent("fetch", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("fetch said: %s", res.Error)
	}
	first := plugintest.Draw(t, radar, "loop", nil, plugintest.Gateways["rich"]...)
	if !first.OK {
		t.Fatalf("loop: %v", first.Error)
	}
	second := plugintest.Draw(t, radar, "loop", nil, plugintest.Gateways["rich"]...)
	b1, _ := json.Marshal(first.Root)
	b2, _ := json.Marshal(second.Root)
	if string(b1) != string(b2) {
		t.Errorf("the loop scene changed between draws of one state:\n%s\n%s", b1, b2)
	}
	// The loop fills the tile's width: no fixed height boxes it in.
	if strings.Contains(string(b1), `"height"`) {
		t.Errorf("the loop image has a fixed height, so it cannot fill the tile's width: %s", b1)
	}
}
