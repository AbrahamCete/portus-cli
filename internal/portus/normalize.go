package portus

import (
	"fmt"
	"html"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

const portusSource = "Puertos del Estado (Portus / SIMO)"

var madridLoc = mustLoadMadrid()

func mustLoadMadrid() *time.Location {
	loc, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		return time.UTC
	}
	return loc
}

// NormalizePlaceType converts a raw Portus tipoUbicacion or user filter into a PlaceType.
func NormalizePlaceType(raw string) (PlaceType, error) {
	switch FoldText(raw) {
	case "puerto", "harbor", "port":
		return PlaceTypeHarbor, nil
	case "localidad", "town", "city", "ciudad", "municipio":
		return PlaceTypeTown, nil
	case "playa", "beach":
		return PlaceTypeBeach, nil
	default:
		return "", &ValidationError{
			Message: fmt.Sprintf("invalid place type %q (valid: puerto, localidad, playa)", raw),
		}
	}
}

// NormalizeVariable validates and normalizes a Portus station variable name.
func NormalizeVariable(raw string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(raw))
	for _, valid := range ValidVariables {
		if v == valid {
			return valid, nil
		}
	}
	return "", &ValidationError{
		Message: fmt.Sprintf("invalid variable %q (valid: %s)", raw, strings.Join(ValidVariables, ", ")),
	}
}

// FoldText lowercases and strips common Spanish/Latin diacritics for accent-insensitive search.
func FoldText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case 'á', 'à', 'ä', 'â', 'ã':
			b.WriteByte('a')
		case 'é', 'è', 'ë', 'ê':
			b.WriteByte('e')
		case 'í', 'ì', 'ï', 'î':
			b.WriteByte('i')
		case 'ó', 'ò', 'ö', 'ô', 'õ':
			b.WriteByte('o')
		case 'ú', 'ù', 'ü', 'û':
			b.WriteByte('u')
		case 'ñ':
			b.WriteByte('n')
		case 'ç':
			b.WriteByte('c')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normalizePlace(raw rawPlace) (Place, bool) {
	name := strings.TrimSpace(html.UnescapeString(raw.Nombre))
	if raw.ID <= 0 || name == "" {
		return Place{}, false
	}
	pt, err := NormalizePlaceType(raw.TipoUbicacion)
	if err != nil {
		// Fall back conservatively to town if Portus adds a new coastal place type.
		pt = PlaceTypeTown
	}
	return Place{
		ID:        raw.ID,
		Name:      name,
		Type:      pt,
		RawType:   strings.TrimSpace(raw.TipoUbicacion),
		Latitude:  raw.Latitud.Ptr(),
		Longitude: raw.Longitud.Ptr(),
		Region:    cleanPlaceholderString(raw.Region),
		SubZoneID: raw.SubZona,
	}, true
}

func placeTypeRank(t PlaceType) int {
	switch t {
	case PlaceTypeHarbor:
		return 0
	case PlaceTypeTown:
		return 1
	default:
		return 2
	}
}

func filterAndRankPlaces(all []Place, query string, filterType PlaceType, limit int) []Place {
	foldedQ := FoldText(query)
	type scored struct {
		place Place
		rank  int
	}
	matches := make([]scored, 0, len(all))
	for _, p := range all {
		if filterType != "" && p.Type != filterType {
			continue
		}
		if foldedQ == "" {
			matches = append(matches, scored{place: p, rank: 0})
			continue
		}
		foldedName := FoldText(p.Name)
		rank := -1
		switch {
		case foldedName == foldedQ:
			rank = 0
		case strings.HasPrefix(foldedName, foldedQ):
			rank = 1
		case containsToken(foldedName, foldedQ):
			rank = 2
		case strings.Contains(foldedName, foldedQ):
			rank = 3
		}
		if rank >= 0 {
			matches = append(matches, scored{place: p, rank: rank})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].rank != matches[j].rank {
			return matches[i].rank < matches[j].rank
		}
		ri, rj := placeTypeRank(matches[i].place.Type), placeTypeRank(matches[j].place.Type)
		if ri != rj {
			return ri < rj
		}
		ni, nj := FoldText(matches[i].place.Name), FoldText(matches[j].place.Name)
		if ni != nj {
			return ni < nj
		}
		return matches[i].place.ID < matches[j].place.ID
	})

	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]Place, len(matches))
	for i, m := range matches {
		out[i] = m.place
	}
	return out
}

func containsToken(text, query string) bool {
	tokens := strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '/' || r == '-' || r == '(' || r == ')' || r == ',' || r == '.'
	})
	for _, tok := range tokens {
		if tok == query || strings.HasPrefix(tok, query) {
			return true
		}
	}
	return false
}

func parseEpochSeconds(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" || strings.EqualFold(s, "none") {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(s, 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(sec, 0).In(madridLoc), true
}

func parsePortusTimestamp(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "none") {
		return ""
	}
	layouts := []string{
		"2006-01-02 15:04:05.0",
		"2006-01-02 15:04:05",
		time.RFC3339,
	}
	for _, layout := range layouts {
		if layout == time.RFC3339 {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts.In(madridLoc).Format(time.RFC3339)
			}
			continue
		}
		if ts, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return ts.In(madridLoc).Format(time.RFC3339)
		}
	}
	return s
}

func cleanPlaceholderString(s string) string {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", "none", "null", "n/a", "novalid":
		return ""
	default:
		return s
	}
}

func roundTo(val float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	return math.Round(val*pow) / pow
}

func normalizeSeaState(place Place, raw rawSimoExtended) (*SeaState, error) {
	state := &SeaState{
		Place:  place,
		Source: portusSource,
	}
	var latest time.Time
	recordTime := func(rawEpoch string) string {
		t, ok := parseEpochSeconds(rawEpoch)
		if !ok {
			return ""
		}
		if t.After(latest) {
			latest = t
		}
		return t.Format(time.RFC3339)
	}

	hasAnySection := false
	if len(raw.Swell) > 0 {
		hasAnySection = true
		s := raw.Swell[0]
		state.WaveHeightM = s.Hm0.Ptr()
		state.WavePeakPeriodS = s.Tp.Ptr()
		if s.Tm.Valid {
			state.WaveMeanPeriodS = s.Tm.Ptr()
		} else if s.Tm02.Valid {
			state.WaveMeanPeriodS = s.Tm02.Ptr()
		}
		state.WaveDirDeg = s.Dmd.Ptr()
		state.WaveStation = cleanPlaceholderString(s.Station)
		state.WaveAt = recordTime(s.Date)
	}
	if len(raw.Wind) > 0 {
		hasAnySection = true
		w := raw.Wind[0]
		state.WindSpeedKmh = w.VvMd.Ptr()
		state.WindDirDeg = w.DvMd.Ptr()
		state.WindStation = cleanPlaceholderString(w.Station)
		state.WindAt = recordTime(w.Date)
	}
	if len(raw.Temperature) > 0 {
		hasAnySection = true
		state.WaterTempC = raw.Temperature[0].Ts.Ptr()
		recordTime(raw.Temperature[0].Date)
	}
	if len(raw.AirTemp) > 0 {
		hasAnySection = true
		state.AirTempC = raw.AirTemp[0].Ta.Ptr()
		recordTime(raw.AirTemp[0].Date)
	}
	if len(raw.Pressure) > 0 {
		hasAnySection = true
		state.PressureHPa = raw.Pressure[0].Ps.Ptr()
		recordTime(raw.Pressure[0].Date)
	}
	if len(raw.Salinity) > 0 {
		hasAnySection = true
		state.SalinityPSU = raw.Salinity[0].Sa.Ptr()
		recordTime(raw.Salinity[0].Date)
	}
	if len(raw.Level) > 0 {
		hasAnySection = true
		state.SeaLevelM = raw.Level[0].Nivel.Ptr()
		recordTime(raw.Level[0].Date)
	}
	if len(raw.Ocean) > 0 {
		hasAnySection = true
		state.CurrentSpeedCms = raw.Ocean[0].VcMd.Ptr()
		state.CurrentDirDeg = raw.Ocean[0].DcMd.Ptr()
		recordTime(raw.Ocean[0].Date)
	}
	if len(raw.Alert) > 0 {
		hasAnySection = true
		a := raw.Alert[0]
		alerts := &SeaAlerts{
			Surf:     cleanPlaceholderString(a.Surf),
			SeaLevel: cleanPlaceholderString(a.SeaLevel),
			Wind:     cleanPlaceholderString(a.Wind),
			Combined: cleanPlaceholderString(a.Combined),
		}
		if alerts.Surf != "" || alerts.SeaLevel != "" || alerts.Wind != "" || alerts.Combined != "" {
			state.Alerts = alerts
		}
	}

	if !hasAnySection {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed SIMO sea-state response for place %d: no known sections present", place.ID)}
	}
	if !latest.IsZero() {
		state.ObservedAt = latest.Format(time.RFC3339)
	}
	return state, nil
}

// NormalizeDailyForecast converts a raw SIMO daily_extended map into sorted daily forecast entries.
// Placeholder tides with epoch "0" or invalid/None levels are omitted.
func NormalizeDailyForecast(raw map[string][]RawDailyEntry, maxDays int) ([]DailyForecastDay, error) {
	if len(raw) == 0 {
		return nil, &UpstreamError{Message: "malformed SIMO daily forecast response: empty day map"}
	}
	type dayKey struct {
		epoch int64
		key   string
	}
	keys := make([]dayKey, 0, len(raw))
	for k := range raw {
		sec, err := strconv.ParseInt(strings.TrimSpace(k), 10, 64)
		if err != nil || sec <= 0 {
			return nil, &UpstreamError{Message: fmt.Sprintf("malformed SIMO daily forecast key %q", k)}
		}
		keys = append(keys, dayKey{epoch: sec, key: k})
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].epoch < keys[j].epoch })

	if maxDays > 0 && len(keys) > maxDays {
		keys = keys[:maxDays]
	}

	days := make([]DailyForecastDay, 0, len(keys))
	for _, dk := range keys {
		entries := raw[dk.key]
		if len(entries) == 0 {
			continue
		}
		e := entries[0]
		dayDate := time.Unix(dk.epoch, 0).In(madridLoc).Format("2006-01-02")

		tides := make([]TideEvent, 0, 4)
		addTide := func(kind, rawDate string, level NullableFloat) {
			ts, ok := parseEpochSeconds(rawDate)
			if !ok || !level.Valid {
				return
			}
			tides = append(tides, TideEvent{
				Type:      kind,
				Timestamp: ts.Format(time.RFC3339),
				LevelM:    roundTo(level.Value, 3),
			})
		}
		addTide("high", e.HighTide1Date, e.HighTide1Level)
		addTide("high", e.HighTide2Date, e.HighTide2Level)
		addTide("low", e.LowTide1Date, e.LowTide1Level)
		addTide("low", e.LowTide2Date, e.LowTide2Level)

		sort.Slice(tides, func(i, j int) bool { return tides[i].Timestamp < tides[j].Timestamp })

		days = append(days, DailyForecastDay{
			Date:           dayDate,
			MaxWaveHeightM: e.WaveHeightM.Ptr(),
			WindSpeedKmh:   e.WindSpeedKmh.Ptr(),
			WindDirDeg:     e.WindDirDeg.Ptr(),
			AlertSurf:      cleanPlaceholderString(e.AlertSurf),
			AlertWind:      cleanPlaceholderString(e.AlertWind),
			Tides:          tides,
		})
	}
	return days, nil
}

func normalizeHourlyWaves(place Place, pt rawGridPoint, raw []rawPredEntry, maxHours int) *HourlyWaves {
	hours := make([]HourlyWavePoint, 0, len(raw))
	for _, entry := range raw {
		kind := "forecast"
		if strings.EqualFold(FoldText(entry.TipoDato), "analisis") {
			kind = "analysis"
		}
		hp := HourlyWavePoint{
			Timestamp: parsePortusTimestamp(entry.Fecha),
			Kind:      kind,
		}
		for _, p := range entry.Datos {
			if !p.Valor.Valid {
				continue
			}
			param := strings.TrimSpace(p.NombreParametro)
			variable := strings.ToUpper(strings.TrimSpace(p.VariableParametro))
			switch variable {
			case "MAR TOTAL":
				switch {
				case strings.EqualFold(param, "Hs(m)"):
					v := roundTo(p.Valor.Value, 3)
					hp.WaveHeightM = &v
				case strings.EqualFold(param, "Tp(s)"):
					v := roundTo(p.Valor.Value, 2)
					hp.WavePeakPeriodS = &v
				case strings.EqualFold(param, "Tz(s)") || strings.EqualFold(param, "Tm02(s)"):
					v := roundTo(p.Valor.Value, 2)
					hp.WaveMeanPeriodS = &v
				case strings.EqualFold(param, "Dir"):
					v := roundTo(p.Valor.Value, 1)
					hp.WaveDirDeg = &v
				}
			case "MAR DE FONDO":
				if strings.EqualFold(param, "Hs(m)") {
					v := roundTo(p.Valor.Value, 3)
					hp.SwellHeightM = &v
				}
			case "MAR DE VIENTO":
				if strings.EqualFold(param, "Hs(m)") {
					v := roundTo(p.Valor.Value, 3)
					hp.WindSeaHeightM = &v
				}
			case "VIENTO":
				switch {
				case strings.EqualFold(param, "Vv(m/s)"):
					ms := roundTo(p.Valor.Value, 2)
					kmh := roundTo(p.Valor.Value*3.6, 2)
					hp.WindSpeedMs = &ms
					hp.WindSpeedKmh = &kmh
				case strings.EqualFold(param, "Dir"):
					v := roundTo(p.Valor.Value, 1)
					hp.WindDirDeg = &v
				}
			}
		}
		hours = append(hours, hp)
	}
	sort.Slice(hours, func(i, j int) bool { return hours[i].Timestamp < hours[j].Timestamp })
	if maxHours > 0 && len(hours) > maxHours {
		hours = hours[:maxHours]
	}
	model := strings.TrimSpace(pt.Modelo)
	if model == "" {
		model = "portus"
	}
	return &HourlyWaves{
		Place:         place,
		GridPointID:   pt.ID,
		GridPointName: strings.TrimSpace(pt.Nombre),
		Model:         model,
		Hours:         hours,
		Source:        portusSource,
	}
}

func stationKind(raw rawStation) string {
	switch {
	case raw.Boya:
		return "buoy"
	case raw.Mareografo:
		return "tide_gauge"
	case raw.Radar:
		return "radar"
	case raw.Meteorologica:
		return "weather_station"
	default:
		return "station"
	}
}

func normalizeStation(variable string, raw rawStation) Station {
	network := ""
	if raw.Red != nil {
		network = strings.TrimSpace(html.UnescapeString(raw.Red.Nombre))
	}
	return Station{
		ID:            raw.ID,
		Name:          strings.TrimSpace(html.UnescapeString(raw.Nombre)),
		Variable:      variable,
		Active:        raw.Estado == 0 && raw.Disponible,
		StateCode:     raw.Estado,
		Available:     raw.Disponible,
		Network:       network,
		Kind:          stationKind(raw),
		SensorType:    strings.TrimSpace(raw.TipoSensor),
		Model:         strings.TrimSpace(raw.ModeloEstacion),
		Latitude:      raw.Latitud.Ptr(),
		Longitude:     raw.Longitud.Ptr(),
		DepthOrAltM:   raw.AltitudProfundidad.Ptr(),
		CadenceMin:    raw.Cadencia.Ptr(),
		Incident:      cleanPlaceholderString(raw.Incidencia),
		LastReadingAt: parsePortusTimestamp(raw.MaxFechaAna),
	}
}

// NormalizeStationObservation scales each non-faulty reading by 1/factor and drops invalid/faulty entries.
func NormalizeStationObservation(stationID int, raw RawStationObservation) *StationObservation {
	readings := make([]StationReading, 0, len(raw.Datos))
	for _, m := range raw.Datos {
		if !m.Valor.Valid || m.Averia {
			continue
		}
		val := m.Valor.Value
		if m.Factor > 0 {
			val = val / m.Factor
		}
		code := strings.TrimSpace(m.NombreColumna)
		if code == "" {
			code = strings.TrimSpace(m.ParamEseoo)
		}
		readings = append(readings, StationReading{
			ParameterID: m.ID,
			Variable:    strings.TrimSpace(m.Variable),
			Code:        code,
			Name:        strings.TrimSpace(m.NombreParametro),
			Value:       roundTo(val, 4),
			Unit:        strings.TrimSpace(m.Unidad),
		})
	}
	return &StationObservation{
		StationID:  stationID,
		ObservedAt: parsePortusTimestamp(raw.Fecha),
		Readings:   readings,
		Source:     portusSource,
	}
}
