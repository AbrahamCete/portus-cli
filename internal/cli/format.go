package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

var (
	ansiCSIRegex = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	ansiOSCRegex = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiEscRegex = regexp.MustCompile(`\x1b[@-_]`)
)

// sanitizeText removes ANSI escape sequences and ASCII/C1 control characters
// before printing untrusted upstream text to a terminal in --human mode.
func sanitizeText(s string) string {
	s = ansiOSCRegex.ReplaceAllString(s, "")
	s = ansiCSIRegex.ReplaceAllString(s, "")
	s = ansiEscRegex.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func formatFloat(v *float64, decimals int, unit string) string {
	if v == nil {
		return "n/a"
	}
	format := fmt.Sprintf("%%.%df", decimals)
	if unit == "" {
		return fmt.Sprintf(format, *v)
	}
	return fmt.Sprintf(format+" %s", *v, unit)
}

func renderPlacesHuman(w io.Writer, places []portus.Place) {
	if len(places) == 0 {
		_, _ = fmt.Fprintln(w, "No matching coastal places found.")
		return
	}
	_, _ = fmt.Fprintf(w, "%-6s  %-8s  %-6s  %s\n", "ID", "TYPE", "REGION", "NAME")
	for _, p := range places {
		_, _ = fmt.Fprintf(w, "%-6d  %-8s  %-6s  %s\n",
			p.ID,
			sanitizeText(string(p.Type)),
			sanitizeText(p.Region),
			sanitizeText(p.Name),
		)
	}
}

func renderSeaStateHuman(w io.Writer, s *portus.SeaState) {
	_, _ = fmt.Fprintf(w, "Place:      %s (%s, id=%d)\n", sanitizeText(s.Place.Name), sanitizeText(string(s.Place.Type)), s.Place.ID)
	if s.ObservedAt != "" {
		_, _ = fmt.Fprintf(w, "Observed:   %s\n", sanitizeText(s.ObservedAt))
	}
	if s.WaveHeightM != nil || s.WavePeakPeriodS != nil || s.WaveDirDeg != nil {
		_, _ = fmt.Fprintf(w, "Waves:      Hs %s | Tp %s | Tm %s | Dir %s\n",
			formatFloat(s.WaveHeightM, 2, "m"),
			formatFloat(s.WavePeakPeriodS, 1, "s"),
			formatFloat(s.WaveMeanPeriodS, 1, "s"),
			formatFloat(s.WaveDirDeg, 0, "deg"),
		)
	}
	if s.WindSpeedKmh != nil || s.WindDirDeg != nil {
		_, _ = fmt.Fprintf(w, "Wind:       %s | Dir %s\n",
			formatFloat(s.WindSpeedKmh, 1, "km/h"),
			formatFloat(s.WindDirDeg, 0, "deg"),
		)
	}
	if s.WaterTempC != nil || s.AirTempC != nil {
		_, _ = fmt.Fprintf(w, "Temp:       Water %s | Air %s\n",
			formatFloat(s.WaterTempC, 1, "°C"),
			formatFloat(s.AirTempC, 1, "°C"),
		)
	}
	if s.SeaLevelM != nil || s.PressureHPa != nil || s.SalinityPSU != nil {
		_, _ = fmt.Fprintf(w, "Sea/Atmos:  Level %s | Pressure %s | Salinity %s\n",
			formatFloat(s.SeaLevelM, 3, "m"),
			formatFloat(s.PressureHPa, 1, "hPa"),
			formatFloat(s.SalinityPSU, 2, "PSU"),
		)
	}
	if s.CurrentSpeedCms != nil || s.CurrentDirDeg != nil {
		_, _ = fmt.Fprintf(w, "Currents:   %s | Dir %s\n",
			formatFloat(s.CurrentSpeedCms, 1, "cm/s"),
			formatFloat(s.CurrentDirDeg, 0, "deg"),
		)
	}
	if s.Alerts != nil {
		_, _ = fmt.Fprintf(w, "Alerts:     surf=%s wind=%s sea_level=%s combined=%s\n",
			emptyDash(s.Alerts.Surf),
			emptyDash(s.Alerts.Wind),
			emptyDash(s.Alerts.SeaLevel),
			emptyDash(s.Alerts.Combined),
		)
	}
}

func renderDailyForecastHuman(w io.Writer, f *portus.DailyForecast) {
	_, _ = fmt.Fprintf(w, "Forecast:   %s (%s, id=%d)\n", sanitizeText(f.Place.Name), sanitizeText(string(f.Place.Type)), f.Place.ID)
	for _, d := range f.Days {
		_, _ = fmt.Fprintf(w, "\n%s  MaxWave %s | Wind %s (dir %s) | Alerts surf=%s wind=%s\n",
			sanitizeText(d.Date),
			formatFloat(d.MaxWaveHeightM, 2, "m"),
			formatFloat(d.WindSpeedKmh, 1, "km/h"),
			formatFloat(d.WindDirDeg, 0, "deg"),
			emptyDash(d.AlertSurf),
			emptyDash(d.AlertWind),
		)
		if len(d.Tides) == 0 {
			_, _ = fmt.Fprintln(w, "  Tides: none reported")
			continue
		}
		for _, t := range d.Tides {
			_, _ = fmt.Fprintf(w, "  %-4s tide  %s  %.3f m\n", sanitizeText(t.Type), sanitizeText(t.Timestamp), t.LevelM)
		}
	}
}

func renderHourlyWavesHuman(w io.Writer, h *portus.HourlyWaves) {
	_, _ = fmt.Fprintf(w, "Hourly Waves: %s (id=%d) — Grid %d (%s, model=%s)\n",
		sanitizeText(h.Place.Name),
		h.Place.ID,
		h.GridPointID,
		sanitizeText(h.GridPointName),
		sanitizeText(h.Model),
	)
	_, _ = fmt.Fprintf(w, "%-25s  %-8s  %-8s  %-7s  %-7s  %-10s\n", "TIMESTAMP", "KIND", "Hs(m)", "Tp(s)", "DIR", "WIND")
	for _, pt := range h.Hours {
		_, _ = fmt.Fprintf(w, "%-25s  %-8s  %-8s  %-7s  %-7s  %-10s\n",
			sanitizeText(pt.Timestamp),
			sanitizeText(pt.Kind),
			formatFloat(pt.WaveHeightM, 2, ""),
			formatFloat(pt.WavePeakPeriodS, 1, ""),
			formatFloat(pt.WaveDirDeg, 0, "°"),
			formatFloat(pt.WindSpeedKmh, 1, "km/h"),
		)
	}
}

func renderStationsHuman(w io.Writer, variable string, stations []portus.Station) {
	if len(stations) == 0 {
		_, _ = fmt.Fprintf(w, "No stations found for %s.\n", sanitizeText(variable))
		return
	}
	_, _ = fmt.Fprintf(w, "%-6s  %-6s  %-14s  %-15s  %s\n", "ID", "ACTIVE", "KIND", "NETWORK", "NAME")
	for _, st := range stations {
		active := "no"
		if st.Active {
			active = "yes"
		}
		_, _ = fmt.Fprintf(w, "%-6d  %-6s  %-14s  %-15s  %s\n",
			st.ID,
			active,
			sanitizeText(st.Kind),
			sanitizeText(st.Network),
			sanitizeText(st.Name),
		)
	}
}

func renderStationObsHuman(w io.Writer, obs *portus.StationObservation) {
	_, _ = fmt.Fprintf(w, "Station:    %d\n", obs.StationID)
	if obs.ObservedAt != "" {
		_, _ = fmt.Fprintf(w, "Observed:   %s\n", sanitizeText(obs.ObservedAt))
	}
	if len(obs.Readings) == 0 {
		_, _ = fmt.Fprintln(w, "No valid sensor readings reported.")
		return
	}
	_, _ = fmt.Fprintf(w, "%-10s  %-12s  %-14s  %s\n", "VARIABLE", "CODE", "VALUE", "PARAMETER")
	for _, r := range obs.Readings {
		val := fmt.Sprintf("%.4g", r.Value)
		if r.Unit != "" {
			val += " " + sanitizeText(r.Unit)
		}
		_, _ = fmt.Fprintf(w, "%-10s  %-12s  %-14s  %s\n",
			sanitizeText(r.Variable),
			sanitizeText(r.Code),
			val,
			sanitizeText(r.Name),
		)
	}
}

func emptyDash(s string) string {
	s = sanitizeText(s)
	if s == "" {
		return "-"
	}
	return s
}
