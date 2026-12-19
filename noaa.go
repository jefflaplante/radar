// Package radar gathers NOAA/NWS radar and surface observations for a
// radar site and its ASOS stations.
//
// Sources, both keyless and public:
//
//   - RIDGE radar images, per station:
//     https://radar.weather.gov/ridge/standard/<ID>_loop.gif (animated,
//     one frame per volume scan, ~4-6 min) and <ID>_0.gif (latest single
//     frame). A HEAD tells when the loop last changed.
//   - api.weather.gov station observations: the latest observation of an
//     ASOS station near the radar, unitCode-aware, in the units the
//     owner reads: degF, mi, inHg, mph.
package radar

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Base URLs, overridden in tests. NewClient consults the environment
// once, so the plugintest gateway can point the plugin at httptest
// fakes with RADAR_RIDGE_BASE and RADAR_API_BASE.
var (
	ridgeBase = "https://radar.weather.gov/ridge/standard/"
	apiBase   = "https://api.weather.gov/"
)

func overrideBasesFromEnv() {
	if v := os.Getenv("RADAR_RIDGE_BASE"); v != "" {
		ridgeBase = v
	}
	if v := os.Getenv("RADAR_API_BASE"); v != "" {
		apiBase = v
	}
}

// Client fetches NOAA data.
type Client struct {
	HTTP *http.Client
	Now  func() time.Time
}

// NewClient is a client with the default clock and HTTP settings.
func NewClient() *Client {
	overrideBasesFromEnv()
	return &Client{HTTP: &http.Client{Timeout: 20 * time.Second}, Now: time.Now}
}

// radarLoop is what a RIDGE HEAD tells about one radar site.
type radarLoop struct {
	ID       string
	Modified time.Time
}

func (c *Client) httpGet(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// api.weather.gov asks for one; RIDGE ignores it.
	req.Header.Set("User-Agent", "(radar plugin, github.com/jefflaplante/radar)")
	req.Header.Set("Accept", "application/geo+json, application/json, image/gif, */*")
	return c.HTTP.Do(req)
}

// loopInfo HEADs the loop GIF and reports its last-modified time. An
// error that is not a refusal: NWS being down is a sentence for the
// caller, and the view still draws from cache.
func (c *Client) loopInfo(ctx context.Context, id string) (radarLoop, error) {
	u := ridgeBase + url.PathEscape(id) + "_loop.gif"
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return radarLoop{}, err
	}
	req.Header.Set("User-Agent", "(radar plugin, github.com/jefflaplante/radar)")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return radarLoop{}, fmt.Errorf("NWS radar unreachable: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return radarLoop{}, fmt.Errorf("no RIDGE loop for radar %s (check the ID)", id)
	}
	if res.StatusCode != http.StatusOK {
		return radarLoop{}, fmt.Errorf("NWS said %s for the %s loop", res.Status, id)
	}
	out := radarLoop{ID: id}
	if lm := res.Header.Get("Last-Modified"); lm != "" {
		if t, err := http.ParseTime(lm); err == nil {
			out.Modified = t
		}
	}
	if out.Modified.IsZero() {
		out.Modified = c.Now()
	}
	return out, nil
}

// obs is one surface observation, converted to the owner's units.
type obs struct {
	Station      string
	Name         string
	Time         time.Time
	TempF        *float64
	DewpointF    *float64
	RelHum       *float64
	WindMPH      *float64
	GustMPH      *float64
	WindDirDeg   *float64
	PressureIN   *float64
	VisibilityMI *float64
	Precip1hrIN  *float64
	Condition    string
}

func num(p **float64, v any) {
	f, ok := v.(float64)
	if ok {
		*p = &f
	}
}

// fetchObs reads the latest observation of one station and converts it
// by unitCode, so a station that reports in other units still lands
// right. knownName is the name read on an earlier fetch: when it is not
// empty, the station resource is not asked again. A station with no
// recent report returns a refusal: the caller records it and goes on.
func (c *Client) fetchObs(ctx context.Context, station, knownName string) (obs, error) {
	u := apiBase + "stations/" + url.PathEscape(station) + "/observations/latest"
	res, err := c.httpGet(ctx, u)
	if err != nil {
		return obs{}, fmt.Errorf("api.weather.gov unreachable: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return obs{}, fmt.Errorf("no station %s on api.weather.gov (check the ID)", station)
	}
	if res.StatusCode != http.StatusOK {
		return obs{}, fmt.Errorf("api.weather.gov said %s for %s", res.Status, station)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return obs{}, err
	}
	var doc struct {
		Properties struct {
			Timestamp          time.Time `json:"timestamp"`
			TextDescription    string    `json:"textDescription"`
			Temperature        obsQty    `json:"temperature"`
			Dewpoint           obsQty    `json:"dewpoint"`
			RelativeHumidity   obsQty    `json:"relativeHumidity"`
			WindSpeed          obsQty    `json:"windSpeed"`
			WindGust           obsQty    `json:"windGust"`
			WindDirection      obsQty    `json:"windDirection"`
			BarometricPressure obsQty    `json:"barometricPressure"`
			Visibility         obsQty    `json:"visibility"`
			PrecipLastHour     obsQty    `json:"precipLastHour"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return obs{}, fmt.Errorf("bad observation for %s: %w", station, err)
	}
	p := doc.Properties
	if p.Timestamp.IsZero() {
		return obs{}, fmt.Errorf("no observation for %s", station)
	}
	// The station's place name comes from the station resource itself;
	// the observation payload does not carry it. A name known from an
	// earlier fetch is reused, so a tick asks one request per station,
	// not two.
	name := knownName
	if name == "" {
		if n, err := c.stationName(ctx, station); err == nil {
			name = n
		}
	}
	o := obs{
		Station:   station,
		Name:      name,
		Time:      p.Timestamp,
		Condition: strings.TrimSpace(p.TextDescription),
	}
	num(&o.TempF, unitF(p.Temperature))
	num(&o.DewpointF, unitF(p.Dewpoint))
	num(&o.RelHum, unitPct(p.RelativeHumidity))
	num(&o.WindMPH, unitMPH(p.WindSpeed))
	num(&o.GustMPH, unitMPH(p.WindGust))
	num(&o.WindDirDeg, unitDeg(p.WindDirection))
	num(&o.PressureIN, unitIN(p.BarometricPressure))
	num(&o.VisibilityMI, unitMI(p.Visibility))
	num(&o.Precip1hrIN, unitINprecip(p.PrecipLastHour))
	return o, nil
}

// obsQty is one quantity of an api.weather.gov observation.
type obsQty struct {
	Value    *float64 `json:"value"`
	UnitCode string   `json:"unitCode"`
}

// unitF converts a temperature to degF by its unitCode.
func unitF(q obsQty) any {
	if q.Value == nil {
		return nil
	}
	switch q.UnitCode {
	case "wmoUnit:degC":
		return *q.Value*9/5 + 32
	case "wmoUnit:degF":
		return *q.Value
	case "wmoUnit:K":
		return (*q.Value-273.15)*9/5 + 32
	}
	return nil
}

// unitPct converts a relative humidity to per cent.
func unitPct(q obsQty) any {
	if q.Value == nil || q.UnitCode != "wmoUnit:percent" {
		return nil
	}
	return *q.Value
}

// unitMPH converts a speed to mph.
func unitMPH(q obsQty) any {
	if q.Value == nil {
		return nil
	}
	switch q.UnitCode {
	case "wmoUnit:km_h-1":
		return *q.Value / 1.609344
	case "wmoUnit:m_s-1":
		return *q.Value * 2.236936
	case "wmoUnit:mi_h-1":
		return *q.Value
	case "wmoUnit:kn_ut":
		return *q.Value * 1.150779
	}
	return nil
}

// unitDeg is a wind direction in degrees.
func unitDeg(q obsQty) any {
	if q.Value == nil || q.UnitCode != "wmoUnit:degree_(angle)" {
		return nil
	}
	return *q.Value
}

// unitIN converts a pressure to inches of mercury.
func unitIN(q obsQty) any {
	if q.Value == nil {
		return nil
	}
	switch q.UnitCode {
	case "wmoUnit:Pa":
		return *q.Value / 3386.389
	case "wmoUnit:hPa":
		return *q.Value * 0.02952998
	case "wmoUnit:inHg":
		return *q.Value
	}
	return nil
}

// unitMI converts a length to statute miles.
func unitMI(q obsQty) any {
	if q.Value == nil {
		return nil
	}
	switch q.UnitCode {
	case "wmoUnit:m":
		return *q.Value / 1609.344
	case "wmoUnit:km":
		return *q.Value / 1.609344
	case "wmoUnit:mi":
		return *q.Value
	case "wmoUnit:ft":
		return *q.Value / 5280
	}
	return nil
}

// unitINprecip converts a precipitation amount to inches.
func unitINprecip(q obsQty) any {
	if q.Value == nil {
		return nil
	}
	switch q.UnitCode {
	case "wmoUnit:m":
		return *q.Value * 39.37008
	case "wmoUnit:mm":
		return *q.Value / 25.4
	case "wmoUnit:in_i":
		return *q.Value
	}
	return nil
}

// compass names a wind direction from its degrees.
func compass(deg float64) string {
	names := []string{"N", "NNE", "NE", "ENE", "E", "ESE", "SE", "SSE",
		"S", "SSW", "SW", "WSW", "W", "WNW", "NW", "NNW"}
	i := int(((deg + 11.25) / 22.5))
	return names[i%16]
}

// stationName reads the station resource's place name. A failure is not
// one: the row still shows the station ID.
func (c *Client) stationName(ctx context.Context, station string) (string, error) {
	u := apiBase + "stations/" + url.PathEscape(station)
	res, err := c.httpGet(ctx, u)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("api.weather.gov said %s", res.Status)
	}
	var doc struct {
		Properties struct {
			Name string `json:"name"`
		} `json:"properties"`
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", err
	}
	return strings.TrimSpace(doc.Properties.Name), nil
}
