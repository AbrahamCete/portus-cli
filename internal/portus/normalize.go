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

const (
	sourceSIMO   = "Puertos del Estado (SIMO)"
	sourcePortus = "Puertos del Estado (Portus API)"
)

// NormalizePlaceType converts a raw Portus tipoUbicacion or user filter into a PlaceType.
func NormalizePlaceType(raw string) (PlaceType, error) {
	switch FoldText(raw) {
	case "puerto", "harbor":
		return PlaceTypeHarbor, nil
	case "localidad", "town":
		return PlaceTypeTown, nil
	case "playa", "beach":
		return PlaceTypeBeach, nil
	default:
		return "", &ValidationError{
			Message: fmt.Sprintf("invalid place type %q (valid: puerto, localidad, playa, harbor, town, beach)", raw),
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

// FoldText lowercases and strips both precomposed Spanish/Latin diacritics and
// Unicode combining diacritical marks (NFD) for accent-insensitive search.
func FoldText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		// Drop Unicode Combining Diacritical Marks (U+0300..U+036F) so NFD equals NFC.
		if r >= 0x0300 && r <= 0x036F {
			continue
		}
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
		// Never falsely claim an unrecognized category is a town (L4).
		pt = PlaceTypeUnknown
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
	case PlaceTypeBeach:
		return 2
	default:
		return 3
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
		out[i] = clonePlace(m.place)
	}
	return out
}

func clonePlace(p Place) Place {
	if p.Latitude != nil {
		v := *p.Latitude
		p.Latitude = &v
	}
	if p.Longitude != nil {
		v := *p.Longitude
		p.Longitude = &v
	}
	return p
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

func parseEpochSecondsUTC(raw string) (time.Time, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" || strings.EqualFold(s, "none") || strings.EqualFold(s, "null") {
		return time.Time{}, false, nil
	}
	sec, err := strconv.ParseInt(s, 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}, false, &UpstreamError{Message: fmt.Sprintf("unparseable epoch timestamp %q", raw)}
	}
	return time.Unix(sec, 0).UTC(), true, nil
}

func parsePortusTimeUTC(raw string) (time.Time, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "none") || strings.EqualFold(s, "null") {
		return time.Time{}, false, nil
	}
	layouts := []string{
		"2006-01-02 15:04:05.000",
		"2006-01-02 15:04:05.0",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	}
	for _, layout := range layouts {
		if layout == time.RFC3339 || layout == time.RFC3339Nano {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts.UTC(), true, nil
			}
			continue
		}
		if ts, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return ts.UTC(), true, nil
		}
	}
	return time.Time{}, false, &UpstreamError{Message: fmt.Sprintf("unparseable Portus timestamp %q", raw)}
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

func safeRoundTo(val float64, decimals int) (float64, bool) {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, false
	}
	pow := math.Pow(10, float64(decimals))
	scaled := val * pow
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) {
		return 0, false
	}
	out := math.Round(scaled) / pow
	if math.IsNaN(out) || math.IsInf(out, 0) {
		return 0, false
	}
	return out, true
}

func normalizeSeaState(place Place, raw rawSimoExtended) (*SeaState, error) {
	state := &SeaState{
		Place:  clonePlace(place),
		Source: sourceSIMO,
	}
	var latest time.Time
	recordTime := func(component, rawEpoch string) (string, error) {
		t, ok, err := parseEpochSecondsUTC(rawEpoch)
		if err != nil {
			return "", &UpstreamError{Message: fmt.Sprintf("malformed SIMO %s timestamp %q for place %d", component, rawEpoch, place.ID)}
		}
		if !ok {
			return "", nil
		}
		if t.After(latest) {
			latest = t
		}
		return t.Format(time.RFC3339), nil
	}

	hasAnyData := false
	if len(raw.Swell) > 0 {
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
		ts, err := recordTime("swell", s.Date)
		if err != nil {
			return nil, err
		}
		state.WaveAt = ts
		if state.WaveHeightM != nil || state.WavePeakPeriodS != nil || state.WaveMeanPeriodS != nil || state.WaveDirDeg != nil {
			hasAnyData = true
		}
	}
	if len(raw.Wind) > 0 {
		w := raw.Wind[0]
		state.WindSpeedKmh = w.VvMd.Ptr()
		state.WindDirDeg = w.DvMd.Ptr()
		if state.WindDirDeg != nil {
			state.WindDirConvention = WindConventionSIMORaw
		}
		state.WindStation = cleanPlaceholderString(w.Station)
		ts, err := recordTime("wind", w.Date)
		if err != nil {
			return nil, err
		}
		state.WindAt = ts
		if state.WindSpeedKmh != nil || state.WindDirDeg != nil {
			hasAnyData = true
		}
	}
	if len(raw.Temperature) > 0 {
		state.WaterTempC = raw.Temperature[0].Ts.Ptr()
		ts, err := recordTime("temperature", raw.Temperature[0].Date)
		if err != nil {
			return nil, err
		}
		state.WaterTempAt = ts
		if state.WaterTempC != nil {
			hasAnyData = true
		}
	}
	if len(raw.AirTemp) > 0 {
		state.AirTempC = raw.AirTemp[0].Ta.Ptr()
		ts, err := recordTime("AirTemp", raw.AirTemp[0].Date)
		if err != nil {
			return nil, err
		}
		state.AirTempAt = ts
		if state.AirTempC != nil {
			hasAnyData = true
		}
	}
	if len(raw.Pressure) > 0 {
		state.PressureHPa = raw.Pressure[0].Ps.Ptr()
		ts, err := recordTime("pressure", raw.Pressure[0].Date)
		if err != nil {
			return nil, err
		}
		state.PressureAt = ts
		if state.PressureHPa != nil {
			hasAnyData = true
		}
	}
	if len(raw.Salinity) > 0 {
		state.SalinityPSU = raw.Salinity[0].Sa.Ptr()
		ts, err := recordTime("salinity", raw.Salinity[0].Date)
		if err != nil {
			return nil, err
		}
		state.SalinityAt = ts
		if state.SalinityPSU != nil {
			hasAnyData = true
		}
	}
	if len(raw.Level) > 0 {
		state.SeaLevelM = raw.Level[0].Nivel.Ptr()
		state.SeaLevelStation = cleanPlaceholderString(raw.Level[0].Station)
		ts, err := recordTime("level", raw.Level[0].Date)
		if err != nil {
			return nil, err
		}
		state.SeaLevelAt = ts
		if state.SeaLevelM != nil {
			state.SeaLevelReference = SeaLevelRefSIMOUnspecified
			hasAnyData = true
		}
	}
	if len(raw.Ocean) > 0 {
		state.CurrentSpeedCms = raw.Ocean[0].VcMd.Ptr()
		state.CurrentDirDeg = raw.Ocean[0].DcMd.Ptr()
		ts, err := recordTime("ocean", raw.Ocean[0].Date)
		if err != nil {
			return nil, err
		}
		state.CurrentAt = ts
		if state.CurrentSpeedCms != nil || state.CurrentDirDeg != nil {
			hasAnyData = true
		}
	}
	if len(raw.Alert) > 0 {
		a := raw.Alert[0]
		alerts := &SeaAlerts{
			Surf:     cleanPlaceholderString(a.Surf),
			SeaLevel: cleanPlaceholderString(a.SeaLevel),
			Wind:     cleanPlaceholderString(a.Wind),
			Combined: cleanPlaceholderString(a.Combined),
		}
		if alerts.Surf != "" || alerts.SeaLevel != "" || alerts.Wind != "" || alerts.Combined != "" {
			state.Alerts = alerts
			hasAnyData = true
		}
	}

	if !hasAnyData {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed SIMO sea-state response for place %d: no usable measurements present", place.ID)}
	}
	if !latest.IsZero() {
		state.LatestComponentAt = latest.Format(time.RFC3339)
	}
	return state, nil
}

// NormalizeDailyForecast converts a raw SIMO daily_extended map into sorted UTC daily forecast entries.
// Placeholder tides with epoch "0" or invalid/None levels are omitted; tides are sorted by instant.
// Empty/unusable day entries are filtered BEFORE applying maxDays (M5).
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

	type timedTide struct {
		at   time.Time
		tide TideEvent
	}

	days := make([]DailyForecastDay, 0, len(keys))
	for _, dk := range keys {
		entries := raw[dk.key]
		if len(entries) == 0 {
			continue
		}
		e := entries[0]
		dayDate := time.Unix(dk.epoch, 0).UTC().Format("2006-01-02")

		tides := make([]timedTide, 0, 4)
		addTide := func(kind, rawDate string, level NullableFloat) error {
			ts, hasDate, err := parseEpochSecondsUTC(rawDate)
			if err != nil {
				return &UpstreamError{Message: fmt.Sprintf("malformed SIMO %s tide timestamp %q for day %s", kind, rawDate, dayDate)}
			}
			if !hasDate {
				if level.Valid {
					return &UpstreamError{Message: fmt.Sprintf("malformed SIMO %s tide for day %s: level %.3f present without valid timestamp", kind, dayDate, level.Value)}
				}
				return nil
			}
			if !level.Valid {
				return &UpstreamError{Message: fmt.Sprintf("malformed SIMO %s tide for day %s: timestamp %q missing valid level", kind, dayDate, rawDate)}
			}
			rounded, ok := safeRoundTo(level.Value, 3)
			if !ok {
				return &UpstreamError{Message: fmt.Sprintf("malformed SIMO %s tide level overflow for day %s", kind, dayDate)}
			}
			tides = append(tides, timedTide{
				at: ts,
				tide: TideEvent{
					Type:      kind,
					Timestamp: ts.Format(time.RFC3339),
					LevelM:    rounded,
				},
			})
			return nil
		}
		if err := addTide("high", e.HighTide1Date, e.HighTide1Level); err != nil {
			return nil, err
		}
		if err := addTide("high", e.HighTide2Date, e.HighTide2Level); err != nil {
			return nil, err
		}
		if err := addTide("low", e.LowTide1Date, e.LowTide1Level); err != nil {
			return nil, err
		}
		if err := addTide("low", e.LowTide2Date, e.LowTide2Level); err != nil {
			return nil, err
		}

		sort.Slice(tides, func(i, j int) bool { return tides[i].at.Before(tides[j].at) })
		outTides := make([]TideEvent, len(tides))
		for i, tt := range tides {
			outTides[i] = tt.tide
		}

		alertSurf := cleanPlaceholderString(e.AlertSurf)
		alertWind := cleanPlaceholderString(e.AlertWind)
		if !e.WaveHeightM.Valid && !e.WindSpeedKmh.Valid && !e.WindDirDeg.Valid &&
			alertSurf == "" && alertWind == "" && len(outTides) == 0 {
			continue
		}

		windConv := ""
		if e.WindDirDeg.Valid {
			windConv = WindConventionSIMORaw
		}

		days = append(days, DailyForecastDay{
			Date:              dayDate,
			MaxWaveHeightM:    e.WaveHeightM.Ptr(),
			WindSpeedKmh:      e.WindSpeedKmh.Ptr(),
			WindDirDeg:        e.WindDirDeg.Ptr(),
			WindDirConvention: windConv,
			AlertSurf:         alertSurf,
			AlertWind:         alertWind,
			Tides:             outTides,
		})
	}

	if len(days) == 0 {
		return nil, &UpstreamError{Message: "malformed SIMO daily forecast response: no usable day entries"}
	}
	if maxDays > 0 && len(days) > maxDays {
		days = days[:maxDays]
	}
	return days, nil
}

func normalizeHourlyWaves(place Place, pt rawGridPoint, validatedModel string, raw []rawPredEntry, maxHours int, includePast bool, now time.Time) (*HourlyWaves, error) {
	type timedPoint struct {
		at    time.Time
		point HourlyWavePoint
	}
	all := make([]timedPoint, 0, len(raw))
	for i, entry := range raw {
		ts, ok, err := parsePortusTimeUTC(entry.Fecha)
		if err != nil || !ok {
			return nil, &UpstreamError{Message: fmt.Sprintf("malformed hourly forecast entry %d: invalid timestamp %q", i, entry.Fecha)}
		}
		var kind string
		switch FoldText(entry.TipoDato) {
		case "analisis":
			kind = "analysis"
		case "prediccion":
			kind = "forecast"
		default:
			return nil, &UpstreamError{Message: fmt.Sprintf("malformed hourly forecast entry %d: unrecognized tipoDato %q", i, entry.TipoDato)}
		}

		hp := HourlyWavePoint{
			Timestamp: ts.Format(time.RFC3339),
			Kind:      kind,
		}
		hasMetric := false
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
					if v, ok := safeRoundTo(p.Valor.Value, 3); ok {
						hp.WaveHeightM = &v
						hasMetric = true
					}
				case strings.EqualFold(param, "Tp(s)"):
					if v, ok := safeRoundTo(p.Valor.Value, 2); ok {
						hp.WavePeakPeriodS = &v
						hasMetric = true
					}
				case strings.EqualFold(param, "Tz(s)") || strings.EqualFold(param, "Tm02(s)"):
					if v, ok := safeRoundTo(p.Valor.Value, 2); ok {
						hp.WaveMeanPeriodS = &v
						hasMetric = true
					}
				case strings.EqualFold(param, "Dir"):
					if v, ok := safeRoundTo(p.Valor.Value, 1); ok {
						hp.WaveDirDeg = &v
						hasMetric = true
					}
				}
			case "MAR DE FONDO":
				if strings.EqualFold(param, "Hs(m)") {
					if v, ok := safeRoundTo(p.Valor.Value, 3); ok {
						hp.SwellHeightM = &v
						hasMetric = true
					}
				}
			case "MAR DE VIENTO":
				if strings.EqualFold(param, "Hs(m)") {
					if v, ok := safeRoundTo(p.Valor.Value, 3); ok {
						hp.WindSeaHeightM = &v
						hasMetric = true
					}
				}
			case "VIENTO":
				switch {
				case strings.EqualFold(param, "Vv(m/s)"):
					ms, ok1 := safeRoundTo(p.Valor.Value, 2)
					kmh, ok2 := safeRoundTo(p.Valor.Value*3.6, 2)
					if ok1 && ok2 {
						hp.WindSpeedMs = &ms
						hp.WindSpeedKmh = &kmh
						hasMetric = true
					}
				case strings.EqualFold(param, "Dir"):
					if v, ok := safeRoundTo(p.Valor.Value, 1); ok {
						hp.WindDirDeg = &v
						hasMetric = true
					}
				}
			}
		}
		if !hasMetric {
			continue
		}
		all = append(all, timedPoint{at: ts, point: hp})
	}
	if len(all) == 0 {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed hourly wave forecast for grid point %d: no usable entries", pt.ID)}
	}

	// Sort strictly by UTC instant before any filtering or truncation (M4).
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	runStart := all[0].at.Format(time.RFC3339)

	selected := make([]HourlyWavePoint, 0, len(all))
	cutoff := now.UTC().Truncate(time.Hour)
	for _, item := range all {
		if !includePast {
			if item.point.Kind == "analysis" || item.at.Before(cutoff) {
				continue
			}
		}
		selected = append(selected, item.point)
	}
	if len(selected) == 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no future hourly wave forecast points available for grid point %d (run started %s; pass --all to view past run hours)", pt.ID, runStart)}
	}
	if maxHours > 0 && len(selected) > maxHours {
		selected = selected[:maxHours]
	}

	return &HourlyWaves{
		Place:             clonePlace(place),
		GridPointID:       pt.ID,
		GridPointName:     strings.TrimSpace(html.UnescapeString(pt.Nombre)),
		Model:             validatedModel,
		Timezone:          "UTC",
		RunStartUTC:       runStart,
		IncludesPast:      includePast,
		WindDirConvention: WindConventionPortusModel,
		Hours:             selected,
		Source:            sourcePortus,
	}, nil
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

func normalizeStation(variable string, raw rawStation) (Station, error) {
	network := ""
	if raw.Red != nil {
		network = strings.TrimSpace(html.UnescapeString(raw.Red.Nombre))
	}
	maxAna := ""
	ts, ok, err := parsePortusTimeUTC(raw.MaxFechaAna)
	if err != nil {
		return Station{}, &UpstreamError{Message: fmt.Sprintf("malformed station %d (%s): invalid maxFechaAna %q", raw.ID, strings.TrimSpace(raw.Nombre), raw.MaxFechaAna)}
	}
	if ok {
		maxAna = ts.Format(time.RFC3339)
	}
	var stateCode *int
	active := false
	if raw.Estado != nil {
		v := *raw.Estado
		stateCode = &v
		active = v == 0 && raw.Disponible
	}
	return Station{
		ID:                   raw.ID,
		Name:                 strings.TrimSpace(html.UnescapeString(raw.Nombre)),
		Variable:             variable,
		Active:               active,
		StateCode:            stateCode,
		Available:            raw.Disponible,
		Network:              network,
		Kind:                 stationKind(raw),
		SensorType:           strings.TrimSpace(raw.TipoSensor),
		Model:                strings.TrimSpace(raw.ModeloEstacion),
		Latitude:             raw.Latitud.Ptr(),
		Longitude:            raw.Longitud.Ptr(),
		DepthOrAltM:          raw.AltitudProfundidad.Ptr(),
		CadenceMin:           raw.Cadencia.Ptr(),
		CatalogIncident:      cleanPlaceholderString(raw.Incidencia),
		CatalogMaxAnalysisAt: maxAna,
	}, nil
}

// NormalizeStationObservation validates scale factors, separates lat/lon metadata
// from measured readings, rejects overflow/conflicting duplicate readings and
// unparseable timestamps, and returns *NotFoundError if no usable measured reading remains.
func NormalizeStationObservation(stationID int, raw RawStationObservation) (*StationObservation, error) {
	obs := &StationObservation{
		StationID: stationID,
		Readings:  make([]StationReading, 0, len(raw.Datos)),
		Source:    sourcePortus,
	}
	ts, ok, err := parsePortusTimeUTC(raw.Fecha)
	if err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed observation timestamp %q for station %d", raw.Fecha, stationID)}
	}
	if ok {
		obs.ObservedAt = ts.Format(time.RFC3339)
	}

	type readingKey struct {
		variable string
		id       int
		code     string
	}
	seen := make(map[readingKey]float64, len(raw.Datos))
	hasSeaLevel := false

	for _, m := range raw.Datos {
		if !m.Valor.Valid || m.Averia {
			continue
		}
		// Require a finite, strictly positive scale factor (M2): never assume factor == 1.
		if !m.Factor.Valid || m.Factor.Value <= 0 || math.IsNaN(m.Factor.Value) || math.IsInf(m.Factor.Value, 0) {
			continue
		}
		scaled := m.Valor.Value / m.Factor.Value
		val, ok := safeRoundTo(scaled, 4)
		if !ok {
			return nil, &UpstreamError{Message: fmt.Sprintf("station %d parameter %d overflowed numeric range after scaling", stationID, m.ID)}
		}

		variable := strings.ToUpper(strings.TrimSpace(m.Variable))
		code := strings.TrimSpace(m.NombreColumna)
		if code == "" {
			code = strings.TrimSpace(m.ParamEseoo)
		}

		// Separate station coordinate rows (empty variable, lat/lon) from sensor measurements (M1).
		if variable == "" && (strings.EqualFold(code, "lat") || strings.EqualFold(code, "lon") || m.ID == 18 || m.ID == 19) {
			v := val
			if strings.EqualFold(code, "lat") || m.ID == 18 {
				obs.Latitude = &v
			} else {
				obs.Longitude = &v
			}
			continue
		}
		if variable == "" {
			continue
		}

		key := readingKey{variable: variable, id: m.ID, code: strings.ToLower(code)}
		if prev, dup := seen[key]; dup {
			if math.Abs(prev-val) > 1e-6 {
				return nil, &UpstreamError{Message: fmt.Sprintf("station %d returned conflicting duplicate values for %s/%s (%.4g vs %.4g)", stationID, variable, code, prev, val)}
			}
			continue
		}
		seen[key] = val

		if variable == "SEA_LEVEL" {
			hasSeaLevel = true
		}

		obs.Readings = append(obs.Readings, StationReading{
			ParameterID: m.ID,
			Variable:    variable,
			Code:        code,
			Name:        strings.TrimSpace(html.UnescapeString(m.NombreParametro)),
			Value:       val,
			Unit:        strings.TrimSpace(m.Unidad),
		})
	}

	if len(obs.Readings) == 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no usable sensor readings available for station %d", stationID)}
	}
	if hasSeaLevel {
		obs.SeaLevelReference = SeaLevelRefGaugeUnspecified
	}
	return obs, nil
}
