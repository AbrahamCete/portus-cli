package cli

import (
	"bytes"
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

// sanitizeText removes ANSI escape sequences, ASCII/C1 controls, Unicode BiDi
// overrides/isolates, and flattens Unicode line/paragraph separators before
// printing untrusted upstream text in --human mode (L6).
func sanitizeText(s string) string {
	s = ansiOSCRegex.ReplaceAllString(s, "")
	s = ansiCSIRegex.ReplaceAllString(s, "")
	s = ansiEscRegex.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			continue
		case r == '\u061C' || r == '\u200E' || r == '\u200F' ||
			(r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069'):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func writeJSON(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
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

func renderPlacesHuman(w io.Writer, places []portus.Place) error {
	var buf bytes.Buffer
	if len(places) == 0 {
		fmt.Fprintln(&buf, "No matching coastal places found.")
	} else {
		fmt.Fprintf(&buf, "%-6s  %-8s  %-6s  %s\n", "ID", "TYPE", "REGION", "NAME")
		for _, p := range places {
			fmt.Fprintf(&buf, "%-6d  %-8s  %-6s  %s\n",
				p.ID,
				sanitizeText(string(p.Type)),
				emptyDash(p.Region),
				sanitizeText(p.Name),
			)
		}
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func renderSeaStateHuman(w io.Writer, s *portus.SeaState) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Place:            %s (%s, id=%d)\n", sanitizeText(s.Place.Name), sanitizeText(string(s.Place.Type)), s.Place.ID)
	if s.LatestComponentAt != "" {
		fmt.Fprintf(&buf, "Latest component: %s\n", sanitizeText(s.LatestComponentAt))
	}
	if s.WaveHeightM != nil || s.WavePeakPeriodS != nil || s.WaveMeanPeriodS != nil || s.WaveDirDeg != nil {
		line := fmt.Sprintf("Waves:            Hs %s | Tp %s | Tm %s | Dir %s",
			formatFloat(s.WaveHeightM, 2, "m"),
			formatFloat(s.WavePeakPeriodS, 1, "s"),
			formatFloat(s.WaveMeanPeriodS, 1, "s"),
			formatFloat(s.WaveDirDeg, 0, "deg"),
		)
		if s.WaveAt != "" {
			line += fmt.Sprintf(" (@ %s)", sanitizeText(s.WaveAt))
		}
		fmt.Fprintln(&buf, line)
	}
	if s.WindSpeedKmh != nil || s.WindDirDeg != nil {
		line := fmt.Sprintf("Wind:             %s | Dir %s (SIMO raw)",
			formatFloat(s.WindSpeedKmh, 1, "km/h"),
			formatFloat(s.WindDirDeg, 0, "deg"),
		)
		if s.WindAt != "" {
			line += fmt.Sprintf(" (@ %s)", sanitizeText(s.WindAt))
		}
		fmt.Fprintln(&buf, line)
	}
	if s.WaterTempC != nil || s.AirTempC != nil {
		fmt.Fprintf(&buf, "Temp:             Water %s | Air %s\n",
			formatFloat(s.WaterTempC, 1, "°C"),
			formatFloat(s.AirTempC, 1, "°C"),
		)
	}
	if s.SeaLevelM != nil {
		meta := "SIMO ref — not comparable to station gauge"
		if s.SeaLevelStation != "" || s.SeaLevelAt != "" {
			meta = fmt.Sprintf("station %s @ %s; %s", emptyDash(s.SeaLevelStation), emptyDash(s.SeaLevelAt), meta)
		}
		fmt.Fprintf(&buf, "Sea level:        %s (%s)\n", formatFloat(s.SeaLevelM, 3, "m"), meta)
	}
	if s.PressureHPa != nil || s.SalinityPSU != nil {
		fmt.Fprintf(&buf, "Atmos/Salinity:   Pressure %s | Salinity %s\n",
			formatFloat(s.PressureHPa, 1, "hPa"),
			formatFloat(s.SalinityPSU, 2, "PSU"),
		)
	}
	if s.CurrentSpeedCms != nil || s.CurrentDirDeg != nil {
		fmt.Fprintf(&buf, "Currents:         %s | Dir %s\n",
			formatFloat(s.CurrentSpeedCms, 1, "cm/s"),
			formatFloat(s.CurrentDirDeg, 0, "deg"),
		)
	}
	if s.Alerts != nil {
		fmt.Fprintf(&buf, "Alerts:           surf=%s wind=%s sea_level=%s combined=%s\n",
			emptyDash(s.Alerts.Surf),
			emptyDash(s.Alerts.Wind),
			emptyDash(s.Alerts.SeaLevel),
			emptyDash(s.Alerts.Combined),
		)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func renderDailyForecastHuman(w io.Writer, f *portus.DailyForecast) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Forecast:   %s (%s, id=%d) [UTC; SIMO vertical ref]\n", sanitizeText(f.Place.Name), sanitizeText(string(f.Place.Type)), f.Place.ID)
	for _, d := range f.Days {
		fmt.Fprintf(&buf, "\n%s (UTC)  MaxWave %s | Wind %s (dir %s SIMO raw) | Alerts surf=%s wind=%s\n",
			sanitizeText(d.Date),
			formatFloat(d.MaxWaveHeightM, 2, "m"),
			formatFloat(d.WindSpeedKmh, 1, "km/h"),
			formatFloat(d.WindDirDeg, 0, "deg"),
			emptyDash(d.AlertSurf),
			emptyDash(d.AlertWind),
		)
		if len(d.Tides) == 0 {
			fmt.Fprintln(&buf, "  Tides: none reported")
			continue
		}
		for _, t := range d.Tides {
			fmt.Fprintf(&buf, "  %-4s tide  %s  %.3f m\n", sanitizeText(t.Type), sanitizeText(t.Timestamp), t.LevelM)
		}
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func renderHourlyWavesHuman(w io.Writer, h *portus.HourlyWaves) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Hourly Waves: %s (id=%d) — Grid %d (%s, model=%s, UTC, run=%s)\n",
		sanitizeText(h.Place.Name),
		h.Place.ID,
		h.GridPointID,
		sanitizeText(h.GridPointName),
		sanitizeText(h.Model),
		emptyDash(h.RunStartUTC),
	)
	fmt.Fprintf(&buf, "%-20s  %-8s  %-8s  %-7s  %-7s  %-10s\n", "TIMESTAMP(UTC)", "KIND", "Hs(m)", "Tp(s)", "DIR", "WIND")
	for _, pt := range h.Hours {
		fmt.Fprintf(&buf, "%-20s  %-8s  %-8s  %-7s  %-7s  %-10s\n",
			sanitizeText(pt.Timestamp),
			sanitizeText(pt.Kind),
			formatFloat(pt.WaveHeightM, 2, ""),
			formatFloat(pt.WavePeakPeriodS, 1, ""),
			formatFloat(pt.WaveDirDeg, 0, "°"),
			formatFloat(pt.WindSpeedKmh, 1, "km/h"),
		)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func renderStationsHuman(w io.Writer, variable string, stations []portus.Station) error {
	var buf bytes.Buffer
	if len(stations) == 0 {
		fmt.Fprintf(&buf, "No stations found for %s.\n", sanitizeText(variable))
	} else {
		fmt.Fprintf(&buf, "%-6s  %-6s  %-14s  %-15s  %s\n", "ID", "ACTIVE", "KIND", "NETWORK", "NAME")
		for _, st := range stations {
			active := "no"
			if st.Active {
				active = "yes"
			}
			fmt.Fprintf(&buf, "%-6d  %-6s  %-14s  %-15s  %s\n",
				st.ID,
				active,
				sanitizeText(st.Kind),
				sanitizeText(st.Network),
				sanitizeText(st.Name),
			)
		}
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func renderStationObsHuman(w io.Writer, obs *portus.StationObservation) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Station:    %d\n", obs.StationID)
	if obs.ObservedAt != "" {
		fmt.Fprintf(&buf, "Observed:   %s\n", sanitizeText(obs.ObservedAt))
	}
	if obs.Latitude != nil && obs.Longitude != nil {
		fmt.Fprintf(&buf, "Position:   %.4f, %.4f\n", *obs.Latitude, *obs.Longitude)
	}
	if obs.SeaLevelReference != "" {
		fmt.Fprintln(&buf, "Sea level:  station gauge datum (not directly comparable to SIMO sea level)")
	}
	fmt.Fprintf(&buf, "%-10s  %-12s  %-14s  %s\n", "VARIABLE", "CODE", "VALUE", "PARAMETER")
	for _, r := range obs.Readings {
		val := fmt.Sprintf("%.4g", r.Value)
		if r.Unit != "" {
			val += " " + sanitizeText(r.Unit)
		}
		fmt.Fprintf(&buf, "%-10s  %-12s  %-14s  %s\n",
			sanitizeText(r.Variable),
			sanitizeText(r.Code),
			val,
			sanitizeText(r.Name),
		)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func emptyDash(s string) string {
	s = sanitizeText(s)
	if s == "" {
		return "-"
	}
	return s
}
