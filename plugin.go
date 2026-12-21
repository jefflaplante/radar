// Plugin side of radar: the tools, the tiles and the timer, served
// through the aegis-plugin-sdk. `radar conduit manifest|call|view`.
package radar

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/jefflaplante/aegis-plugin-sdk/pathsreport"
	"github.com/jefflaplante/aegis-plugin-sdk/plugin"
	"github.com/jefflaplante/aegis-plugin-sdk/scene"
	"github.com/jefflaplante/aegis-plugin-sdk/schema"
)

// Version is the plugin version, reported in the manifest. A var so a
// build can bake its own (see the Makefile); the value stays semver.
var Version = "0.1.0"

// Commit and BuildDate are baked by the Makefile; defaults keep
// plain `go build` honest.
var (
	Commit    = "none"
	BuildDate = "unknown"
)

// pluginNow is the clock, replaced in tests.
var pluginNow = time.Now

// server is the plugin as one run serves it.
type server struct {
	ctx       context.Context
	dir       string
	statePath string
	report    *pathsreport.Report
}

// NewPlugin describes radar to the SDK. ctx bounds everything one
// request does.
func NewPlugin(ctx context.Context, dirFlag string) *plugin.Plugin {
	s := &server{ctx: ctx}
	s.dir, s.statePath, s.report = Paths(dirFlag, Version)
	p := &plugin.Plugin{
		Name:        "radar",
		Version:     Version,
		Description: "NOAA/NWS weather radar: the animated loop of a NEXRAD site and live observations of nearby ASOS stations.",
		Guide:       pluginGuide,
		Tools:       s.tools(),
		Views:       s.views(),
		Paths:       func() *pathsreport.Report { return s.report },
	}
	return p
}

const pluginGuide = `NOAA/NWS radar for home (default KATX, Camano Island) plus ASOS observations nearby.

- radar_status says what the tiles show and when NOAA was last asked. Read it first.
- radar_fetch refreshes the loop time and the stations' latest observations. Safe and cheap; needs no approval.
- radar_set_station changes the radar site (a NEXRAD ID like KATX, KLGX, KOTX) or the ASOS list (like "KAWO,KBVS"). It changes only local state, and fetches right away.
- The loop tile shows the animated GIF straight from NWS, one frame per volume scan (~4-6 min). The tile's address is tagged with the loop's own mtime, so the gateway refetches when NWS says the picture changed.
- Observations are converted by unitCode to degF/mph/inHg/mi. A station that stopped reporting shows its reason as a row, never a zero.
- Nothing here is gated: reads, fetches and station changes are all safe.`

// tileViews are the views put on the home page. The surface obs view
// is "obs", never "now": Aegis takes a plugin view named "now" for a
// music Now playing tile and runs the Ridgeline lines along it.
var tileViews = []string{"loop", "obs"}

// tools declares the manifest's tools.
func (s *server) tools() []plugin.Tool {
	return []plugin.Tool{
		{
			Name: "status", Description: "Radar state: the site, the stations, when NOAA was last asked.", Effect: plugin.Read,
			Run: s.toolStatus,
		},
		{
			Name: "fetch", Description: "Refresh the radar loop time and the latest observations of the stations from NOAA. Safe and cheap.",
			Input: schema.None(), Effect: plugin.Write, Changes: tileViews,
			Run: s.toolFetch,
		},
		{
			Name: "set_station", Description: "Change the radar site or the observed stations. station is a NEXRAD ID (KATX); asos is a comma-separated list of station IDs (KAWO,KBVS). One or both.",
			Input: schema.Object(map[string]any{
				"station": schema.String("The NEXRAD radar site, like KATX."),
				"asos":    schema.String("Comma-separated ASOS stations, like KAWO,KBVS,KNUW."),
			}), Effect: plugin.Write, Changes: tileViews,
			Run: s.toolSetStation,
		},
		{
			Name: "tick", Description: "Timer round: refresh state when the loop is stale. Called by the gateway, not you.",
			Origins: plugin.TimerOnly, Effect: plugin.Write,
			Run: s.toolTick,
		},
	}
}

// views declares the manifest's views.
func (s *server) views() []plugin.View {
	return []plugin.View{
		{Name: "loop", Title: "Radar loop", Description: "The animated radar loop of the site.", Span: 1, Column: 1,
			Draw: func(v *plugin.ViewCall) (any, error) { return s.drawLoop(), nil }},
		{Name: "obs", Title: "Surface obs", Description: "Latest observations of the nearby ASOS stations.", Span: 1, Column: 2,
			Draw: func(v *plugin.ViewCall) (any, error) { return s.drawObs(), nil }},
		{Name: "stations_sheet", Title: "Stations", Description: "Choose the radar site and the ASOS stations.", Sheet: true,
			Draw: func(v *plugin.ViewCall) (any, error) { return s.drawStationsSheet(), nil }},
	}
}

// ---- state refresh

// refresh asks NOAA for the loop time and every station, and saves what
// it saw. NOAA being down is stored in the state, not returned: the
// tiles draw from cache either way.
func (s *server) refresh(ctx context.Context, st *State) error {
	c := NewClient()
	c.Now = pluginNow
	loop, err := c.loopInfo(ctx, st.RadarID)
	if err != nil {
		st.Err = err.Error()
	} else {
		st.Err = ""
		u := ridgeBase + url.PathEscape(st.RadarID) + "_loop.gif"
		st.Images = ImageState{URL: u, Fetched: pluginNow(), Modified: loop.Modified}
	}
	obss := make([]ObsState, 0, len(st.Stations))
	for _, id := range st.Stations {
		// Reuse the name an earlier fetch read, so a round asks one
		// request per station.
		known := ""
		for _, prev := range st.Obss {
			if prev.Station == id && prev.Err == "" && prev.Name != "" {
				known = prev.Name
				break
			}
		}
		o, err := c.fetchObs(ctx, id, known)
		if err != nil {
			obss = append(obss, ObsState{Station: id, Err: errLine(err.Error())})
			continue
		}
		obss = append(obss, ObsState{
			Station: o.Station, Name: o.Name, At: pluginNow(), When: o.Time,
			TempF: o.TempF, DewpointF: o.DewpointF, RelHum: o.RelHum,
			WindMPH: o.WindMPH, GustMPH: o.GustMPH, WindDirDeg: o.WindDirDeg,
			PressureIN: o.PressureIN, VisibilityMI: o.VisibilityMI,
			Precip1hrIN: o.Precip1hrIN, Condition: o.Condition,
		})
	}
	st.Obss = obss
	// The spark line: the first station that reported.
	for _, o := range obss {
		if o.Err == "" && o.TempF != nil {
			st.History = appendHistory(st.History, o)
			break
		}
	}
	st.FetchedAt = pluginNow()
	return SaveState(s.statePath, st)
}

// stateForDraw loads the state for a view. The first drawing after an
// install has no cache to draw from: read NOAA once, so the tiles are
// not empty until the timer's first round.
func (s *server) stateForDraw(ctx context.Context) *State {
	st := LoadState(s.statePath)
	if st.FetchedAt.IsZero() {
		_ = s.refresh(ctx, st)
		st = LoadState(s.statePath)
	}
	return st
}

// ---- tools

func (s *server) toolStatus(c *plugin.Call) (*plugin.Result, error) {
	st := LoadState(s.statePath)
	lines := []string{fmt.Sprintf("Radar %s, stations %s.", st.RadarID, strings.Join(st.Stations, ", "))}
	if st.FetchedAt.IsZero() {
		lines = append(lines, "NOAA not fetched yet: fetch, or wait for the timer.")
	} else {
		lines = append(lines, fmt.Sprintf("Fetched %s; loop image from %s.",
			agoText(st.FetchedAt, pluginNow()), agoText(st.Images.Modified, pluginNow())))
	}
	if st.Err != "" {
		lines = append(lines, "Last fetch: "+st.Err)
	}
	return &plugin.Result{OK: true, Content: strings.Join(lines, "\n"), Data: st, Changed: []string{}}, nil
}

func (s *server) toolFetch(c *plugin.Call) (*plugin.Result, error) {
	st := LoadState(s.statePath)
	if err := s.refresh(s.ctx, st); err != nil {
		return nil, err
	}
	st = LoadState(s.statePath)
	lines := []string{}
	if st.Err != "" {
		lines = append(lines, "Radar: "+st.Err)
	} else {
		lines = append(lines, fmt.Sprintf("Radar %s loop updated %s.", st.RadarID, agoText(st.Images.Modified, pluginNow())))
	}
	for _, o := range st.Obss {
		if o.Err != "" {
			lines = append(lines, fmt.Sprintf("%s: %s", o.Station, o.Err))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s %s: %s, wind %s, humidity %s%%",
			o.Station, o.Name, fmtF(o.TempF), windText(o), fmt0(o.RelHum)))
	}
	return &plugin.Result{OK: true, Content: strings.Join(lines, "\n"), Data: st, Changed: tileViews}, nil
}

func (s *server) toolSetStation(c *plugin.Call) (*plugin.Result, error) {
	var in struct {
		Station string `json:"station"`
		Asos    string `json:"asos"`
	}
	if err := c.Decode(&in); err != nil {
		return nil, err
	}
	if in.Station == "" && in.Asos == "" {
		return nil, &plugin.Refusal{Reason: "Give station, asos, or both."}
	}
	st := LoadState(s.statePath)
	if in.Station != "" {
		id := strings.ToUpper(strings.TrimSpace(in.Station))
		if !validRadarID(id) {
			return nil, &plugin.Refusal{Reason: fmt.Sprintf("%q is not a NEXRAD ID (3-4 letters, like KATX or KLGX).", in.Station)}
		}
		st.RadarID = id
		// A new site invalidates the cached image.
		st.Images = ImageState{}
	}
	if in.Asos != "" {
		ids := splitIDs(in.Asos)
		if len(ids) == 0 {
			return nil, &plugin.Refusal{Reason: "No station IDs in " + in.Asos + " (expect KAWO,KBVS — 3-4 letters each)."}
		}
		if len(ids) > 6 {
			return nil, &plugin.Refusal{Reason: "At most 6 stations; give the ones you read."}
		}
		st.Stations = ids
		st.Obss = nil
		st.History = nil
	}
	if err := SaveState(s.statePath, st); err != nil {
		return nil, err
	}
	// Fetch right away, so the next draw shows the new choice.
	if err := s.refresh(s.ctx, st); err != nil {
		return nil, err
	}
	st = LoadState(s.statePath)
	content := fmt.Sprintf("Radar %s, stations %s; fetched just now.", st.RadarID, strings.Join(st.Stations, ", "))
	if st.Err != "" {
		content += " Radar fetch failed: " + st.Err
	}
	return &plugin.Result{OK: true, Content: content, Data: st, Changed: tileViews}, nil
}

// nextTick says when the timer should come back: the loop refreshes
// about every 5½ minutes, so ask again shortly after that age, never
// sooner than 30 seconds out.
func (s *server) nextTick(st *State) float64 {
	if st == nil || st.FetchedAt.IsZero() {
		return 0
	}
	const cycle = 330.0
	age := pluginNow().Sub(st.FetchedAt).Seconds()
	next := cycle - age
	if next < 30 {
		next = 30
	}
	if next > cycle {
		next = cycle
	}
	return next
}

// toolTick is the timer's round: refresh when the loop is stale. A
// failed round says so without refusing the rhythm.
func (s *server) toolTick(c *plugin.Call) (*plugin.Result, error) {
	st := LoadState(s.statePath)
	errWord := ""
	if st.FetchedAt.IsZero() || pluginNow().Sub(st.FetchedAt) > 3*time.Minute {
		if err := s.refresh(s.ctx, st); err != nil {
			errWord = err.Error()
		} else {
			st = LoadState(s.statePath)
		}
	}
	res := &plugin.Result{OK: true, Content: "Timer round.", Changed: tileViews, NextTickSeconds: s.nextTick(st)}
	if errWord != "" {
		res.OK = false
		res.Error = errWord
		res.Changed = []string{}
	}
	return res, nil
}

// ---- views

// loopURL is the address the tile names, tagged with the loop's own
// mtime so a redraw fetches it again only when NWS says it changed.
func loopURL(st *State) string {
	if st.Images.URL == "" {
		return ""
	}
	tag := st.Images.Modified.UTC().Format("20060102T150405")
	if tag == "" || strings.HasPrefix(tag, "0001") {
		tag = fmt.Sprintf("%d", st.Images.Fetched.UTC().Unix())
	}
	return st.Images.URL + "?v=" + url.QueryEscape(tag)
}

func (s *server) drawLoop() scene.Node {
	st := s.stateForDraw(s.ctx)
	if st.Images.URL == "" {
		note := "No radar loop yet."
		if st.Err != "" {
			note = "No radar loop: " + errLine(st.Err)
		}
		return scene.VStack(8, scene.Text(st.RadarID, "chip"), scene.Note(note))
	}
	title := scene.Text(st.RadarID, "chip")
	if !st.Images.Modified.IsZero() {
		title = scene.With(scene.Text(st.RadarID+" · "+agoText(st.Images.Modified, pluginNow()), "chip"), "tone", "accent")
	}
	// No fixed height: the gateway writes the GIF's own size (600x550
	// for RIDGE) into the node, so the loop takes the tile's full width
	// and the height its shape calls for. A fixed height boxed it in and
	// left bands either side on a 1-span tile. The client scales the GIF
	// smoothly, so it softens a little when stretched but never blocks.
	img := scene.Image(loopURL(st), "Animated radar loop of "+st.RadarID)
	return scene.VStack(8, title, img)
}

func (s *server) drawObs() scene.Node {
	st := s.stateForDraw(s.ctx)
	kids := []scene.Node{}
	// The headline figures, from the first station that reported.
	var primary *ObsState
	for i := range st.Obss {
		if st.Obss[i].Err == "" && st.Obss[i].TempF != nil {
			primary = &st.Obss[i]
			break
		}
	}
	if primary != nil {
		rh := "–"
		if primary.RelHum != nil {
			rh = fmt.Sprintf("%.0f", *primary.RelHum)
		}
		kids = append(kids, scene.Figures(
			scene.Figure("Temp", fmt.Sprintf("%.0f", *primary.TempF), "°F", primary.Condition),
			scene.Figure("Wind", windText(*primary), "", ""),
			scene.Figure("Humidity", rh, "%", ""),
		))
	}
	items := []scene.Node{}
	for i := range st.Obss {
		o := st.Obss[i]
		if o.Err != "" {
			items = append(items, scene.Item(o.Station, o.Station+" — "+o.Err))
			continue
		}
		items = append(items, scene.Item(o.Station,
			fmt.Sprintf("%s · wind %s · RH %s%% · %s inHg",
				fmtF(o.TempF), windText(o), fmt0(o.RelHum), fmt1(o.PressureIN))))
	}
	switch {
	case len(items) == 0:
		kids = append(kids, scene.Note("No stations yet: open Stations to choose some."))
	default:
		kids = append(kids, scene.List("obs", items...))
	}
	if len(st.History) >= 2 {
		vals := make([]float64, len(st.History))
		for i, p := range st.History {
			vals[i] = p.TempF
		}
		kids = append(kids, scene.Caption("Temp trend (one point per fetch)"))
		kids = append(kids, scene.Spark(vals, "accent"))
	}
	if !st.FetchedAt.IsZero() {
		kids = append(kids, scene.Caption("NWS data "+agoText(st.FetchedAt, pluginNow())))
	}
	return scene.VStack(8, kids...)
}

func (s *server) drawStationsSheet() scene.Node {
	st := s.stateForDraw(s.ctx)
	kids := []scene.Node{}
	kids = append(kids, scene.Text("Radar site", "label"), scene.Text(st.RadarID, "mono"))
	known := []struct{ id, why string }{
		{"KATX", "Camano Island (home)"},
		{"KLGX", "Langley Hill coast"},
		{"KOTX", "Spokane"},
		{"KPDT", "Portland"},
	}
	var siteBtns []scene.Node
	for _, k := range known {
		siteBtns = append(siteBtns, scene.Button("site-"+strings.ToLower(k.id), k.id+" — "+k.why, "set_station", map[string]any{"station": k.id}))
	}
	kids = append(kids, scene.VStack(6, siteBtns...), scene.Divider())
	kids = append(kids, scene.Text("ASOS stations", "label"), scene.Text(strings.Join(st.Stations, ", "), "mono"))
	combos := []struct{ label, ids string }{
		{"KAWO, KBVS, KNUW — Arlington, Burlington, Whidbey", "KAWO,KBVS,KNUW"},
		{"KBLI, KPAE — Bellingham, Everett", "KBLI,KPAE"},
		{"KSEA, KPAE, KAWO — Seattle to Everett", "KSEA,KPAE,KAWO"},
	}
	var asosBtns []scene.Node
	for _, cm := range combos {
		asosBtns = append(asosBtns, scene.Button("asos-"+slug(cm.ids), cm.label, "set_station", map[string]any{"asos": cm.ids}))
	}
	kids = append(kids, scene.VStack(6, asosBtns...))
	return scene.VStack(8, kids...)
}

// ---- small helpers shared with the command line

// slug makes a node id out of a string.
func slug(s string) string {
	s = strings.ToLower(s)
	s = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, s)
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// validRadarID says whether s looks like a NEXRAD site ID.
func validRadarID(s string) bool {
	if len(s) < 3 || len(s) > 4 {
		return false
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

// splitIDs splits a comma-separated list of station IDs, dropping
// duplicates and anything that is not 3-4 letters.
func splitIDs(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		id := strings.ToUpper(strings.TrimSpace(part))
		if id == "" || seen[id] || !isStationID(id) {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// isStationID says whether s looks like an ASOS ID (3-4 letters).
func isStationID(s string) bool {
	if len(s) < 3 || len(s) > 4 {
		return false
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

// RunPlugin is `radar conduit <verb> [name]`: it writes the one JSON
// document and returns an error only for a protocol failure. It always
// resolves the directory the same way as the command line: --dir is not
// passed on the protocol path, so $RADAR_DIR and the default decide.
func RunPlugin(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	return NewPlugin(ctx, "").Main(args, stdin, stdout)
}
