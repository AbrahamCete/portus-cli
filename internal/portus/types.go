package portus

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// PlaceType identifies the normalized Portus coastal location category.
type PlaceType string

const (
	PlaceTypeHarbor  PlaceType = "harbor"
	PlaceTypeTown    PlaceType = "town"
	PlaceTypeBeach   PlaceType = "beach"
	PlaceTypeUnknown PlaceType = "unknown"
)

// Source convention identifiers exposed in JSON/MCP to prevent mixing incompatible
// directional bearings or vertical sea-level datums across Portus and SIMO.
const (
	WindConventionSIMORaw       = "simo_raw_unverified_not_comparable_to_station_from"
	WindConventionPortusModel   = "portus_model_raw"
	SeaLevelRefSIMOUnspecified  = "simo_unspecified_not_comparable_to_station_gauge"
	SeaLevelRefGaugeUnspecified = "station_gauge_datum_not_comparable_to_simo"
)

// ValidVariables lists the official Portus oceanographic station variables.
var ValidVariables = []string{
	"WAVE",
	"WIND",
	"SEA_LEVEL",
	"WATER_TEMP",
	"CURRENTS",
	"SALINITY",
}

// NullableFloat unmarshals numeric JSON values that may be encoded as JSON numbers,
// quoted numeric strings, JSON null, or Portus placeholder strings ("None", "", "NaN").
// It never fabricates 0.0 when the upstream value is absent.
type NullableFloat struct {
	Value float64
	Valid bool
}

// UnmarshalJSON parses a Portus numeric field without fabricating zero values.
func (n *NullableFloat) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		n.Value = 0
		n.Valid = false
		return nil
	}

	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return fmt.Errorf("invalid string numeric value: %w", err)
		}
		s = strings.TrimSpace(s)
		switch strings.ToLower(s) {
		case "", "none", "null", "nan", "n/a", "-", "inf", "+inf", "-inf", "infinity":
			n.Value = 0
			n.Valid = false
			return nil
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return fmt.Errorf("invalid numeric string %q: %w", s, err)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			n.Value = 0
			n.Valid = false
			return nil
		}
		n.Value = v
		n.Valid = true
		return nil
	}

	var v float64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return fmt.Errorf("invalid numeric value %s: %w", string(trimmed), err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		n.Value = 0
		n.Valid = false
		return nil
	}
	n.Value = v
	n.Valid = true
	return nil
}

// Ptr returns a pointer to the float when valid, or nil otherwise.
func (n NullableFloat) Ptr() *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Value
	return &v
}

// ValidationError signals invalid caller arguments or configuration (CLI exit code 2).
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// NotFoundError signals that a requested place, station, or dataset does not exist (CLI exit code 3).
type NotFoundError struct {
	Message string
}

func (e *NotFoundError) Error() string { return e.Message }

// AmbiguousPlaceError signals that a place query matched multiple distinct places (CLI exit code 3).
type AmbiguousPlaceError struct {
	Query        string  `json:"query"`
	TotalMatches int     `json:"total_matches"`
	Candidates   []Place `json:"candidates"`
}

func (e *AmbiguousPlaceError) Error() string {
	total := e.TotalMatches
	if total < len(e.Candidates) {
		total = len(e.Candidates)
	}
	names := make([]string, 0, min(len(e.Candidates), 5))
	for i, c := range e.Candidates {
		if i >= 5 {
			break
		}
		names = append(names, fmt.Sprintf("%s (%s, id=%d)", c.Name, c.Type, c.ID))
	}
	if total > len(e.Candidates) {
		return fmt.Sprintf("ambiguous place %q (showing %d of %d matches): %s", e.Query, len(e.Candidates), total, strings.Join(names, "; "))
	}
	return fmt.Sprintf("ambiguous place %q (%d matches): %s", e.Query, total, strings.Join(names, "; "))
}

// UpstreamError signals a network, HTTP, rate-limit, or malformed upstream contract error (CLI exit code 1).
type UpstreamError struct {
	Message    string
	StatusCode int
	Blocked    bool
	RetryAfter string
	Err        error
}

func (e *UpstreamError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("upstream error (HTTP %d)", e.StatusCode)
}

func (e *UpstreamError) Unwrap() error { return e.Err }

// Place is a normalized Puertos del Estado coastal location (port, town, or beach).
type Place struct {
	ID        int       `json:"id"`
	Name      string    `json:"name"`
	Type      PlaceType `json:"type"`
	RawType   string    `json:"raw_type,omitempty"`
	Latitude  *float64  `json:"latitude,omitempty"`
	Longitude *float64  `json:"longitude,omitempty"`
	Region    string    `json:"region,omitempty"`
	SubZoneID int       `json:"sub_zone_id,omitempty"`
}

// SimoPathSegment returns the SIMO API path segment ("harbor" or "city") for this place.
func (p Place) SimoPathSegment() (string, error) {
	switch p.Type {
	case PlaceTypeHarbor:
		return "harbor", nil
	case PlaceTypeTown, PlaceTypeBeach:
		return "city", nil
	default:
		return "", &UpstreamError{Message: fmt.Sprintf("unsupported coastal place type %q for place %d", p.Type, p.ID)}
	}
}

// SeaAlerts represents coastal alert levels reported by SIMO.
type SeaAlerts struct {
	Surf     string `json:"surf,omitempty"`
	SeaLevel string `json:"sea_level,omitempty"`
	Wind     string `json:"wind,omitempty"`
	Combined string `json:"combined,omitempty"`
}

// SeaState is the normalized current sea-state summary for a coastal place.
// Individual component timestamps and source conventions are preserved because
// SIMO aggregates sensors updated at different instants and uses its own wind
// direction and sea-level vertical reference conventions.
type SeaState struct {
	Place             Place      `json:"place"`
	LatestComponentAt string     `json:"latest_component_at,omitempty"`
	WaveHeightM       *float64   `json:"wave_height_m,omitempty"`
	WavePeakPeriodS   *float64   `json:"wave_peak_period_s,omitempty"`
	WaveMeanPeriodS   *float64   `json:"wave_mean_period_s,omitempty"`
	WaveDirDeg        *float64   `json:"wave_dir_deg,omitempty"`
	WaveStation       string     `json:"wave_station,omitempty"`
	WaveAt            string     `json:"wave_at,omitempty"`
	WindSpeedKmh      *float64   `json:"wind_speed_kmh,omitempty"`
	WindDirDeg        *float64   `json:"wind_dir_deg,omitempty"`
	WindDirConvention string     `json:"wind_dir_convention,omitempty"`
	WindStation       string     `json:"wind_station,omitempty"`
	WindAt            string     `json:"wind_at,omitempty"`
	WaterTempC        *float64   `json:"water_temp_c,omitempty"`
	WaterTempAt       string     `json:"water_temp_at,omitempty"`
	AirTempC          *float64   `json:"air_temp_c,omitempty"`
	AirTempAt         string     `json:"air_temp_at,omitempty"`
	PressureHPa       *float64   `json:"pressure_hpa,omitempty"`
	PressureAt        string     `json:"pressure_at,omitempty"`
	SalinityPSU       *float64   `json:"salinity_psu,omitempty"`
	SalinityAt        string     `json:"salinity_at,omitempty"`
	SeaLevelM         *float64   `json:"sea_level_m,omitempty"`
	SeaLevelStation   string     `json:"sea_level_station,omitempty"`
	SeaLevelAt        string     `json:"sea_level_at,omitempty"`
	SeaLevelReference string     `json:"sea_level_reference,omitempty"`
	CurrentSpeedCms   *float64   `json:"current_speed_cms,omitempty"`
	CurrentDirDeg     *float64   `json:"current_dir_deg,omitempty"`
	CurrentAt         string     `json:"current_at,omitempty"`
	Alerts            *SeaAlerts `json:"alerts,omitempty"`
	Source            string     `json:"source"`
}

// TideEvent is a normalized high or low tide reading in UTC.
type TideEvent struct {
	Type      string  `json:"type"` // "high" or "low"
	Timestamp string  `json:"timestamp"`
	LevelM    float64 `json:"level_m"`
}

// DailyForecastDay is one normalized UTC day of forecast and tide data.
type DailyForecastDay struct {
	Date              string      `json:"date"`
	MaxWaveHeightM    *float64    `json:"max_wave_height_m,omitempty"`
	WindSpeedKmh      *float64    `json:"wind_speed_kmh,omitempty"`
	WindDirDeg        *float64    `json:"wind_dir_deg,omitempty"`
	WindDirConvention string      `json:"wind_dir_convention,omitempty"`
	AlertSurf         string      `json:"alert_surf,omitempty"`
	AlertWind         string      `json:"alert_wind,omitempty"`
	Tides             []TideEvent `json:"tides"`
}

// DailyForecast is the multi-day coastal forecast and tide schedule for a place (UTC day buckets).
type DailyForecast struct {
	Place         Place              `json:"place"`
	Timezone      string             `json:"timezone"`
	TideReference string             `json:"tide_reference"`
	Days          []DailyForecastDay `json:"days"`
	Source        string             `json:"source"`
}

// HourlyWavePoint is one hourly analysis or forecast entry from the Portus wave grid (UTC).
type HourlyWavePoint struct {
	Timestamp       string   `json:"timestamp"`
	Kind            string   `json:"kind"` // "analysis" or "forecast"
	WaveHeightM     *float64 `json:"wave_height_m,omitempty"`
	WavePeakPeriodS *float64 `json:"wave_peak_period_s,omitempty"`
	WaveMeanPeriodS *float64 `json:"wave_mean_period_s,omitempty"`
	WaveDirDeg      *float64 `json:"wave_dir_deg,omitempty"`
	SwellHeightM    *float64 `json:"swell_height_m,omitempty"`
	WindSeaHeightM  *float64 `json:"wind_sea_height_m,omitempty"`
	WindSpeedMs     *float64 `json:"wind_speed_ms,omitempty"`
	WindSpeedKmh    *float64 `json:"wind_speed_kmh,omitempty"`
	WindDirDeg      *float64 `json:"wind_dir_deg,omitempty"`
}

// HourlyWaves is the normalized hourly wave & wind forecast for a place's nearest grid point.
type HourlyWaves struct {
	Place             Place             `json:"place"`
	GridPointID       int               `json:"grid_point_id"`
	GridPointName     string            `json:"grid_point_name,omitempty"`
	Model             string            `json:"model"`
	Timezone          string            `json:"timezone"`
	RunStartUTC       string            `json:"run_start_utc,omitempty"`
	IncludesPast      bool              `json:"includes_past"`
	WindDirConvention string            `json:"wind_dir_convention"`
	Hours             []HourlyWavePoint `json:"hours"`
	Source            string            `json:"source"`
}

// Station represents an oceanographic buoy, tide gauge, weather station, or radar.
// CatalogMaxAnalysisAt and CatalogIncident come from the historical station catalog
// (estaciones/hist/{var}), not from live lastData polling.
type Station struct {
	ID                   int      `json:"id"`
	Name                 string   `json:"name"`
	Variable             string   `json:"variable"`
	Active               bool     `json:"active"`
	StateCode            *int     `json:"state_code,omitempty"`
	Available            bool     `json:"available"`
	Network              string   `json:"network,omitempty"`
	Kind                 string   `json:"kind,omitempty"`
	SensorType           string   `json:"sensor_type,omitempty"`
	Model                string   `json:"model,omitempty"`
	Latitude             *float64 `json:"latitude,omitempty"`
	Longitude            *float64 `json:"longitude,omitempty"`
	DepthOrAltM          *float64 `json:"depth_or_alt_m,omitempty"`
	CadenceMin           *float64 `json:"cadence_min,omitempty"`
	CatalogIncident      string   `json:"catalog_incident,omitempty"`
	CatalogMaxAnalysisAt string   `json:"catalog_max_analysis_at,omitempty"`
}

// StationReading is one valid, scaled sensor reading from a station.
type StationReading struct {
	ParameterID int     `json:"parameter_id"`
	Variable    string  `json:"variable"`
	Code        string  `json:"code"`
	Name        string  `json:"name"`
	Value       float64 `json:"value"`
	Unit        string  `json:"unit,omitempty"`
}

// StationObservation is the latest set of valid sensor readings from an oceanographic station.
type StationObservation struct {
	StationID         int              `json:"station_id"`
	ObservedAt        string           `json:"observed_at,omitempty"`
	Latitude          *float64         `json:"latitude,omitempty"`
	Longitude         *float64         `json:"longitude,omitempty"`
	SeaLevelReference string           `json:"sea_level_reference,omitempty"`
	Readings          []StationReading `json:"readings"`
	Source            string           `json:"source"`
}

// --- Raw upstream payloads ---

type rawPlace struct {
	ID            int           `json:"id"`
	Nombre        string        `json:"nombre"`
	TipoUbicacion string        `json:"tipoUbicacion"`
	Latitud       NullableFloat `json:"latitud"`
	Longitud      NullableFloat `json:"longitud"`
	Region        string        `json:"region"`
	SubZona       int           `json:"subZona"`
}

type rawSimoStatus struct {
	Status  *int     `json:"status"`
	Content []string `json:"content"`
}

type rawSimoExtended struct {
	Status      *int       `json:"status"`
	Content     []string   `json:"content"`
	Swell       []rawSwell `json:"swell"`
	Wind        []rawWind  `json:"wind"`
	Temperature []rawTemp  `json:"temperature"`
	AirTemp     []rawAir   `json:"AirTemp"`
	Pressure    []rawPress `json:"pressure"`
	Salinity    []rawSal   `json:"salinity"`
	Level       []rawLevel `json:"level"`
	Ocean       []rawOcean `json:"ocean"`
	Alert       []rawAlert `json:"alert"`
}

type rawSwell struct {
	Date    string        `json:"date"`
	Station string        `json:"station"`
	Hm0     NullableFloat `json:"hm0"`
	Tp      NullableFloat `json:"tp"`
	Tm      NullableFloat `json:"tm"`
	Tm02    NullableFloat `json:"tm02"`
	Dmd     NullableFloat `json:"dmd"`
}

type rawWind struct {
	Date    string        `json:"date"`
	Station string        `json:"station"`
	VvMd    NullableFloat `json:"vv_md"`
	DvMd    NullableFloat `json:"dv_md"`
}

type rawTemp struct {
	Date    string        `json:"date"`
	Station string        `json:"station"`
	Ts      NullableFloat `json:"ts"`
}

type rawAir struct {
	Date    string        `json:"date"`
	Station string        `json:"station"`
	Ta      NullableFloat `json:"ta"`
}

type rawPress struct {
	Date    string        `json:"date"`
	Station string        `json:"station"`
	Ps      NullableFloat `json:"ps"`
}

type rawSal struct {
	Date    string        `json:"date"`
	Station string        `json:"station"`
	Sa      NullableFloat `json:"sa"`
}

type rawLevel struct {
	Date    string        `json:"date"`
	Station string        `json:"station"`
	Nivel   NullableFloat `json:"nivel"`
}

type rawOcean struct {
	Date    string        `json:"date"`
	Station string        `json:"station"`
	VcMd    NullableFloat `json:"vc_md"`
	DcMd    NullableFloat `json:"dc_md"`
}

type rawAlert struct {
	Surf     string `json:"surf"`
	SeaLevel string `json:"seaLevel"`
	Wind     string `json:"wind"`
	Combined string `json:"combined"`
}

// RawDailyEntry represents one day's raw payload inside SIMO daily_extended.
type RawDailyEntry struct {
	HighTide1Date  string        `json:"high_tide1_date"`
	HighTide1Level NullableFloat `json:"high_tide1_level"`
	HighTide2Date  string        `json:"high_tide2_date"`
	HighTide2Level NullableFloat `json:"high_tide2_level"`
	LowTide1Date   string        `json:"low_tide1_date"`
	LowTide1Level  NullableFloat `json:"low_tide1_level"`
	LowTide2Date   string        `json:"low_tide2_date"`
	LowTide2Level  NullableFloat `json:"low_tide2_level"`
	WaveHeightM    NullableFloat `json:"mt_hm0"`
	WindSpeedKmh   NullableFloat `json:"vv_imd"`
	WindDirDeg     NullableFloat `json:"vv_dmd"`
	AlertSurf      string        `json:"alert_surf"`
	AlertWind      string        `json:"alert_wind"`
}

type rawGridPoint struct {
	ID       int           `json:"id"`
	Nombre   string        `json:"nombre"`
	Modelo   string        `json:"modelo"`
	Latitud  NullableFloat `json:"latitud"`
	Longitud NullableFloat `json:"longitud"`
	Region   string        `json:"region"`
}

type rawPredEntry struct {
	Fecha    string         `json:"fecha"`
	TipoDato string         `json:"tipoDato"`
	Datos    []rawPredParam `json:"datos"`
}

type rawPredParam struct {
	NombreParametro   string        `json:"nombreParametro"`
	VariableParametro string        `json:"variableParametro"`
	Valor             NullableFloat `json:"valor"`
}

type rawStation struct {
	ID                 int           `json:"id"`
	Nombre             string        `json:"nombre"`
	Latitud            NullableFloat `json:"latitud"`
	Longitud           NullableFloat `json:"longitud"`
	Estado             *int          `json:"estado"`
	Disponible         bool          `json:"disponible"`
	Red                *rawNetwork   `json:"red"`
	TipoSensor         string        `json:"tipoSensor"`
	ModeloEstacion     string        `json:"modeloEstacion"`
	AltitudProfundidad NullableFloat `json:"altitudProfundidad"`
	Cadencia           NullableFloat `json:"cadencia"`
	Incidencia         string        `json:"incidencia"`
	MaxFechaAna        string        `json:"maxFechaAna"`
	Boya               bool          `json:"boya"`
	Mareografo         bool          `json:"mareografo"`
	Meteorologica      bool          `json:"meteorologica"`
	Radar              bool          `json:"radar"`
}

type rawNetwork struct {
	Nombre string `json:"nombre"`
}

// RawStationObservation is the raw payload returned by POST /lastData/station/{id}.
type RawStationObservation struct {
	Fecha string             `json:"fecha"`
	Datos []RawStationMetric `json:"datos"`
}

// RawStationMetric is one sensor metric inside RawStationObservation.
type RawStationMetric struct {
	ID              int           `json:"id"`
	NombreParametro string        `json:"nombreParametro"`
	NombreColumna   string        `json:"nombreColumna"`
	ParamEseoo      string        `json:"paramEseoo"`
	Valor           NullableFloat `json:"valor"`
	Factor          NullableFloat `json:"factor"`
	Unidad          string        `json:"unidad"`
	Variable        string        `json:"variable"`
	Averia          bool          `json:"averia"`
}
