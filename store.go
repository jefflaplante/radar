// Package radar — state store: where radar keeps its files, the state
// the tiles draw from, and small formatting helpers.
package radar

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jefflaplante/aegis-plugin-sdk/lock"
	"github.com/jefflaplante/aegis-plugin-sdk/pathsreport"
)

// Paths resolves the state directory in the datadir order: --dir, then
// $RADAR_DIR, then the default ~/.local/share/radar. It reports the
// files for the paths tool and creates nothing.
func Paths(dirFlagArg, version string) (dir string, statePath string, report *pathsreport.Report) {
	r := pathsreport.New("radar", version)
	dir = dirFlagArg
	source := "--dir"
	if dir == "" && os.Getenv("RADAR_DIR") != "" {
		dir = os.Getenv("RADAR_DIR")
		source = "$RADAR_DIR"
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", r
		}
		dir = filepath.Join(home, ".local", "share", "radar")
		source = "default (no $RADAR_DIR)"
	}
	statePath = filepath.Join(dir, "state.json")
	st := pathsreport.Stat("state", statePath, source)
	r.Add("state file", st.Path, st.Source)
	r.AddEnv("RADAR_DIR")
	r.Note("radar keeps one state file whoever runs it; the tiles draw from it without asking NOAA.")
	return dir, statePath, r
}

// DefaultRadar is Camano Island's own NEXRAD.
const DefaultRadar = "KATX"

// DefaultStations are ASOS stations near KATX with reliable reports:
// Arlington (KAWO), Burlington (KBVS), and Whidbey Island (KNUW).
var DefaultStations = []string{"KAWO", "KBVS", "KNUW"}

// ObsState is one cached surface observation.
type ObsState struct {
	Station string    `json:"station"`
	Name    string    `json:"name"`
	At      time.Time `json:"at"`
	When    time.Time `json:"when"`
	TempF   *float64  `json:"temp_f"`
	// ... the rest of the obs fields, by JSON tag.
	DewpointF    *float64 `json:"dewpoint_f"`
	RelHum       *float64 `json:"rel_hum"`
	WindMPH      *float64 `json:"wind_mph"`
	GustMPH      *float64 `json:"gust_mph"`
	WindDirDeg   *float64 `json:"wind_dir_deg"`
	PressureIN   *float64 `json:"pressure_in"`
	VisibilityMI *float64 `json:"visibility_mi"`
	Precip1hrIN  *float64 `json:"precip_1hr_in"`
	Condition    string   `json:"condition"`
	Err          string   `json:"err,omitempty"`
}

// ImageState is one cached radar image.
type ImageState struct {
	URL      string    `json:"url"`
	Fetched  time.Time `json:"fetched"`
	Modified time.Time `json:"modified"`
}

// HistoryPoint is one temperature reading kept for the spark line.
type HistoryPoint struct {
	At    time.Time `json:"at"`
	TempF float64   `json:"temp_f"`
}

// State is what the tiles draw from: which radar and stations, the last
// fetch and what it saw.
type State struct {
	RadarID   string         `json:"radar_id"`
	Stations  []string       `json:"stations"`
	Images    ImageState     `json:"images"`
	Obss      []ObsState     `json:"obs"`
	History   []HistoryPoint `json:"history"`
	FetchedAt time.Time      `json:"fetched_at"`
	Err       string         `json:"err,omitempty"`
}

// LoadState reads the state file; none yet is an empty state at the
// defaults.
func LoadState(statePath string) *State {
	st := &State{RadarID: DefaultRadar, Stations: DefaultStations}
	data, err := os.ReadFile(statePath)
	if err != nil {
		return st
	}
	var got State
	if err := json.Unmarshal(data, &got); err != nil {
		return st
	}
	if got.RadarID != "" {
		st.RadarID = got.RadarID
	}
	if len(got.Stations) > 0 {
		st.Stations = got.Stations
	}
	st.Images = got.Images
	st.Obss = got.Obss
	st.History = got.History
	st.FetchedAt = got.FetchedAt
	st.Err = got.Err
	return st
}

// SaveState writes the state file atomically under the directory lock,
// so a view never reads a half-written file while a write call runs.
func SaveState(statePath string, st *State) error {
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unlock, err := lock.Acquire(filepath.Join(dir, ".lock"), 5*time.Second)
	if err != nil {
		return fmt.Errorf("state lock: %w", err)
	}
	defer unlock()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, statePath)
}

// pruneHistory keeps the temperature spark to a day of half-hour
// spacing, one point per fetch.
func pruneHistory(h []HistoryPoint) []HistoryPoint {
	if len(h) > 48 {
		h = h[len(h)-48:]
	}
	return h
}

// appendHistory adds a point when the primary station reported one.
func appendHistory(h []HistoryPoint, o ObsState) []HistoryPoint {
	if o.Err != "" || o.TempF == nil {
		return h
	}
	return pruneHistory(append(h, HistoryPoint{At: o.When, TempF: *o.TempF}))
}

// stBool is a tiny helper for status lines.
func stBool(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// fmtF formats a temperature or a dash when there is none.
func fmtF(v *float64) string {
	if v == nil {
		return "–"
	}
	return fmt.Sprintf("%.0f°F", *v)
}

// fmt1 formats one decimal or a dash.
func fmt1(v *float64) string {
	if v == nil {
		return "–"
	}
	return strconv.FormatFloat(*v, 'f', 1, 64)
}

// fmt0 formats a whole number or a dash.
func fmt0(v *float64) string {
	if v == nil {
		return "–"
	}
	return strconv.FormatFloat(*v, 'f', 0, 64)
}

// windText renders a wind like "S 12 G 22 mph".
func windText(o ObsState) string {
	if o.WindMPH == nil {
		return "calm"
	}
	s := compass2(o.WindDirDeg) + " " + fmt0(o.WindMPH)
	if o.GustMPH != nil && *o.GustMPH > 0 {
		s += " G" + fmt0(o.GustMPH)
	}
	return s + " mph"
}

// compass2 wraps compass for a nil-safe call.
func compass2(deg *float64) string {
	if deg == nil {
		return "–"
	}
	return compass(*deg)
}

// agoText says how long ago something was.
func agoText(t time.Time, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < 0:
		return "just now"
	case d < 90*time.Second:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm ago", int(d.Hours()), int(d.Minutes())%60)
	default:
		return t.Format("Jan 2 15:04")
	}
}

// errLine is the one-line reason a fetch failed, trimmed for a tile.
func errLine(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 120 {
		s = s[:117] + "…"
	}
	return s
}
