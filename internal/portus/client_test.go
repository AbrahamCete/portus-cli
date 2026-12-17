package portus

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeHelpers(t *testing.T) {
	t.Run("NullableFloat ignores None, null, and empty string without fabricating 0", func(t *testing.T) {
		for _, raw := range []string{`"None"`, `""`, `null`, `"NaN"`} {
			var nf NullableFloat
			if err := json.Unmarshal([]byte(raw), &nf); err != nil {
				t.Fatalf("raw %s returned err: %v", raw, err)
			}
			if nf.Valid {
				t.Fatalf("raw %s should be invalid, got %+v", raw, nf)
			}
		}
		var zero NullableFloat
		if err := json.Unmarshal([]byte(`"0.0"`), &zero); err != nil || !zero.Valid || zero.Value != 0 {
			t.Fatalf("genuine zero failed: %+v %v", zero, err)
		}
		var neg NullableFloat
		if err := json.Unmarshal([]byte(`"-0.133"`), &neg); err != nil || !neg.Valid || math.Abs(neg.Value+0.133) > 1e-6 {
			t.Fatalf("negative float failed: %+v %v", neg, err)
		}
	})

	t.Run("DailyForecast omits placeholder None/0 tides and preserves valid tides", func(t *testing.T) {
		raw := map[string][]RawDailyEntry{
			"1797465600": {{
				HighTide1Date:  "1797512400",
				HighTide1Level: NullableFloat{Value: 0.185, Valid: true},
				HighTide2Date:  "0",
				HighTide2Level: NullableFloat{Valid: false},
				LowTide1Date:   "1797476400",
				LowTide1Level:  NullableFloat{Value: 0.013, Valid: true},
				LowTide2Date:   "0",
				LowTide2Level:  NullableFloat{Valid: false},
				WaveHeightM:    NullableFloat{Value: 0.76, Valid: true},
				WindSpeedKmh:   NullableFloat{Value: 23.868, Valid: true},
				WindDirDeg:     NullableFloat{Value: 318, Valid: true},
				AlertSurf:      "1",
				AlertWind:      "2",
			}},
		}
		days, err := NormalizeDailyForecast(raw, 3)
		if err != nil {
			t.Fatalf("NormalizeDailyForecast failed: %v", err)
		}
		if len(days) != 1 {
			t.Fatalf("len(days) = %d, want 1", len(days))
		}
		if len(days[0].Tides) != 2 {
			t.Fatalf("expected 2 valid tides (placeholder 0/None omitted), got %+v", days[0].Tides)
		}
		if days[0].MaxWaveHeightM == nil || *days[0].MaxWaveHeightM != 0.76 {
			t.Fatalf("unexpected MaxWaveHeightM: %+v", days[0].MaxWaveHeightM)
		}
	})

	t.Run("StationObservation divides valor by factor and drops null/faulty readings", func(t *testing.T) {
		raw := RawStationObservation{
			Fecha: "2026-12-17 11:00:00.0",
			Datos: []RawStationMetric{
				{ID: 13, NombreParametro: "Altura Signif. del Oleaje", NombreColumna: "hm0", Valor: NullableFloat{Value: 162, Valid: true}, Factor: 100, Unidad: "m", Variable: "WAVE"},
				{ID: 34, NombreParametro: "Periodo de Pico", NombreColumna: "tp", Valor: NullableFloat{Value: 1240, Valid: true}, Factor: 100, Unidad: "s", Variable: "WAVE"},
				{ID: 21, NombreParametro: "Dir", NombreColumna: "dmd_p", Valor: NullableFloat{Valid: false}, Factor: 1, Unidad: "deg", Variable: "WAVE"},
				{ID: 99, NombreParametro: "Faulty", NombreColumna: "bad", Valor: NullableFloat{Value: 500, Valid: true}, Factor: 100, Unidad: "m", Variable: "WAVE", Averia: true},
			},
		}
		obs := NormalizeStationObservation(1103, raw)
		if len(obs.Readings) != 2 {
			t.Fatalf("expected 2 valid non-faulty readings, got %+v", obs.Readings)
		}
		if obs.Readings[0].Value != 1.62 || obs.Readings[1].Value != 12.4 {
			t.Fatalf("scaled values wrong: %+v", obs.Readings)
		}
	})
}

func TestClientEndpointsAndGuards(t *testing.T) {
	portusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ubicaciones/":
			_, _ = w.Write([]byte(`[
				{"id":17120,"nombre":"Barcelona","tipoUbicacion":"Puerto","latitud":41.35,"longitud":2.17,"region":"Med","subZona":7},
				{"id":27112,"nombre":"Barcelona","tipoUbicacion":"Localidad","latitud":41.38,"longitud":2.17,"region":"Med","subZona":7},
				{"id":37149,"nombre":"La Nova Ic&agrave;ria (Barcelona)","tipoUbicacion":"Playa","latitud":41.39,"longitud":2.20,"region":"NoValid","subZona":7},
				{"id":32141,"nombre":"A Concha/Espasante","tipoUbicacion":"Playa","latitud":43.72,"longitud":-7.81,"region":"Atl","subZona":21},
				{"id":12130,"nombre":"A Coruña","tipoUbicacion":"Puerto","latitud":43.36,"longitud":-8.37,"region":"Atl","subZona":21}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/estaciones/hist/WAVE":
			_, _ = w.Write([]byte(`[
				{"id":1102,"nombre":"Boya de Pasajes","latitud":43.37,"longitud":-1.89,"estado":3,"disponible":false,"boya":true,"red":{"nombre":"Red costera"}},
				{"id":1103,"nombre":"Boya de Bilbao-Vizcaya","latitud":43.40,"longitud":-3.13,"estado":0,"disponible":true,"boya":true,"red":{"nombre":"Red costera"}}
			]`))
		case r.Method == http.MethodPost && r.URL.Path == "/lastData/station/1103":
			_, _ = w.Write([]byte(`{"fecha":"2026-12-17 11:00:00.0","datos":[{"id":13,"nombreParametro":"Altura Signif. del Oleaje","nombreColumna":"hm0","valor":"162","factor":100.0,"unidad":"m","variable":"WAVE","averia":false}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/puntosMalla/nearest/Wana/17120":
			_, _ = w.Write([]byte(`{"id":712018014,"nombre":"Puerto Barcelona","modelo":"portus","latitud":41.338,"longitud":2.177,"region":"Med"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/predData/portus/WAVE/712018014":
			_, _ = w.Write([]byte(`[
				{"fecha":"2026-12-17 00:00:00.0","tipoDato":"Analisis","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.25"},{"nombreParametro":"Dir","variableParametro":"Mar total","valor":"341"},{"nombreParametro":"Tp(s)","variableParametro":"Mar total","valor":"4.2"},{"nombreParametro":"Hs(m)","variableParametro":"Mar de fondo","valor":"0.02"},{"nombreParametro":"Vv(m/s)","variableParametro":"VIENTO","valor":"2.2"}]},
				{"fecha":"2026-12-17 01:00:00.0","tipoDato":"Prediccion","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.30"},{"nombreParametro":"Tp(s)","variableParametro":"Mar total","valor":"4.5"}]}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer portusSrv.Close()

	simoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/seastate/harbor/17120/extended":
			_, _ = w.Write([]byte(`{"AirTemp":[{"date":"1797508800","station":"2798","ta":"15.29"}],"temperature":[{"date":"1797505200","station":"1731","ts":"15.6"}],"level":[{"date":"1797510420","nivel":"0.245","station":"3758"}],"swell":[{"tm":"3.5","dmd":"180.0","hm0":"0.61","tp":"4.9","station":"1731","date":"1797505200"}],"wind":[{"date":"1797508800","station":"2798","dv_md":"332","vv_md":"12.672"}],"alert":[{"surf":"1","seaLevel":"1","wind":"1","combined":"1"}]}`))
		case "/seastate/harbor/17120/daily_extended":
			_, _ = w.Write([]byte(`{"1797465600":[{"high_tide1_date":"1797512400","high_tide1_level":"0.185","low_tide1_date":"1797476400","low_tide1_level":"0.013","high_tide2_date":"0","high_tide2_level":"None","low_tide2_date":"0","low_tide2_level":"None","mt_hm0":"0.76","vv_imd":"23.868","vv_dmd":"318","alert_surf":"1","alert_wind":"2"}]}`))
		case "/seastate/harbor/999999/extended":
			_, _ = w.Write([]byte(`{"status":-1,"content":["GENERAL_ERROR"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer simoSrv.Close()

	c := NewClient(WithPortusBaseURL(portusSrv.URL), WithSimoBaseURL(simoSrv.URL), WithHTTPClient(portusSrv.Client()), WithRetryDelay(0))
	ctx := context.Background()

	places, err := c.SearchPlaces(ctx, "coruna", "puerto", 10)
	if err != nil || len(places) != 1 || places[0].ID != 12130 {
		t.Fatalf("accent-insensitive SearchPlaces failed: %+v %v", places, err)
	}

	// HTML entities from upstream are unescaped and searchable without accents; "NoValid" region is stripped.
	icaria, err := c.SearchPlaces(ctx, "icaria", "playa", 5)
	if err != nil || len(icaria) != 1 || icaria[0].Name != "La Nova Icària (Barcelona)" || icaria[0].Region != "" {
		t.Fatalf("HTML entity unescape / NoValid region cleanup failed: %+v %v", icaria, err)
	}

	// ResolvePlace disambiguates by ID, by type, and reports ambiguity when multiple exact matches exist.
	if _, err := c.ResolvePlace(ctx, "barcelona", ""); !errors.As(err, new(*AmbiguousPlaceError)) {
		t.Fatalf("expected AmbiguousPlaceError for barcelona without type, got %T (%v)", err, err)
	}
	resolved, err := c.ResolvePlace(ctx, "barcelona", "puerto")
	if err != nil || resolved.ID != 17120 {
		t.Fatalf("ResolvePlace(barcelona, puerto) failed: %+v %v", resolved, err)
	}
	byID, err := c.ResolvePlace(ctx, "27112", "")
	if err != nil || byID.ID != 27112 || byID.Type != PlaceTypeTown {
		t.Fatalf("ResolvePlace by numeric ID failed: %+v %v", byID, err)
	}
	if _, err := c.ResolvePlace(ctx, "atlantis", ""); !errors.As(err, new(*NotFoundError)) {
		t.Fatalf("expected NotFoundError for atlantis, got %T (%v)", err, err)
	}

	state, err := c.SeaState(ctx, Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor})
	if err != nil || state.WaveHeightM == nil || *state.WaveHeightM != 0.61 || state.WaterTempC == nil || *state.WaterTempC != 15.6 {
		t.Fatalf("SeaState failed: %+v %v", state, err)
	}

	_, err = c.SeaState(ctx, Place{ID: 999999, Name: "Missing", Type: PlaceTypeHarbor})
	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("status -1 must return *NotFoundError, got %T (%v)", err, err)
	}

	daily, err := c.DailyForecast(ctx, Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor}, 3)
	if err != nil || len(daily.Days) != 1 || len(daily.Days[0].Tides) != 2 {
		t.Fatalf("DailyForecast failed: %+v %v", daily, err)
	}

	hourly, err := c.HourlyWaves(ctx, Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor}, 24)
	if err != nil || hourly.GridPointID != 712018014 || len(hourly.Hours) != 2 {
		t.Fatalf("HourlyWaves failed: %+v %v", hourly, err)
	}
	if hourly.Hours[0].WaveHeightM == nil || *hourly.Hours[0].WaveHeightM != 0.25 || hourly.Hours[0].SwellHeightM == nil || *hourly.Hours[0].SwellHeightM != 0.02 {
		t.Fatalf("Mar de fondo must not overwrite Mar total Hs(m): %+v", hourly.Hours[0])
	}

	stations, err := c.Stations(ctx, "WAVE", true)
	if err != nil || len(stations) != 1 || stations[0].ID != 1103 {
		t.Fatalf("Stations(activeOnly=true) failed: %+v %v", stations, err)
	}

	obs, err := c.StationObservation(ctx, 1103, []string{"WAVE"})
	if err != nil || len(obs.Readings) != 1 || obs.Readings[0].Value != 1.62 {
		t.Fatalf("StationObservation failed: %+v %v", obs, err)
	}

	// Same-origin redirect guard + 429 block at headers
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("cross-origin target must never be contacted")
	}))
	defer second.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL+"/steal", http.StatusFound)
	}))
	defer redir.Close()

	cRedir := NewClient(WithPortusBaseURL(redir.URL), WithHTTPClient(redir.Client()), WithRetryDelay(0))
	if _, err := cRedir.Places(ctx); err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect block, got %v", err)
	}

	var calls atomic.Int32
	blockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer blockSrv.Close()
	cBlock := NewClient(WithPortusBaseURL(blockSrv.URL), WithHTTPClient(blockSrv.Client()), WithRetryDelay(0))
	_, err = cBlock.Places(ctx)
	var ue *UpstreamError
	if !errors.As(err, &ue) || !ue.Blocked || calls.Load() != 1 {
		t.Fatalf("expected immediate 429 block with 1 attempt: calls=%d err=%v", calls.Load(), err)
	}

	// Transient 503 retries once and succeeds on second attempt.
	var flakyCalls atomic.Int32
	flakySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if flakyCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`[{"id":17120,"nombre":"Barcelona","tipoUbicacion":"Puerto"}]`))
	}))
	defer flakySrv.Close()
	cFlaky := NewClient(WithPortusBaseURL(flakySrv.URL), WithHTTPClient(flakySrv.Client()), WithRetryDelay(0))
	got, err := cFlaky.Places(ctx)
	if err != nil || len(got) != 1 || flakyCalls.Load() != 2 {
		t.Fatalf("expected 503 retry to succeed on 2nd attempt: calls=%d got=%+v err=%v", flakyCalls.Load(), got, err)
	}

	// Malformed 200 SIMO response with no known sections fails as UpstreamError, never fake empty success.
	emptySimo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"unexpected":true}`))
	}))
	defer emptySimo.Close()
	cMalformed := NewClient(WithSimoBaseURL(emptySimo.URL), WithHTTPClient(emptySimo.Client()), WithRetryDelay(0))
	if _, err := cMalformed.SeaState(ctx, Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor}); !errors.As(err, new(*UpstreamError)) {
		t.Fatalf("expected UpstreamError on malformed SIMO response, got %T (%v)", err, err)
	}

	// Input validation errors return *ValidationError without network calls.
	if _, err := c.Stations(ctx, "BOGUS", false); !errors.As(err, new(*ValidationError)) {
		t.Fatalf("expected ValidationError for bogus variable, got %T (%v)", err, err)
	}
	if _, err := c.DailyForecast(ctx, Place{ID: 17120, Type: PlaceTypeHarbor}, 0); !errors.As(err, new(*ValidationError)) {
		t.Fatalf("expected ValidationError for days=0, got %T (%v)", err, err)
	}
	if _, err := c.HourlyWaves(ctx, Place{ID: 17120, Type: PlaceTypeHarbor}, 200); !errors.As(err, new(*ValidationError)) {
		t.Fatalf("expected ValidationError for hours=200, got %T (%v)", err, err)
	}
}

func TestClientLive(t *testing.T) {
	if testing.Short() || os.Getenv("PORTUS_LIVE") != "1" {
		t.Skip("set PORTUS_LIVE=1 and omit -short to run live Portus API tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c := NewClient()
	places, err := c.SearchPlaces(ctx, "barcelona", "puerto", 5)
	if err != nil || len(places) == 0 {
		t.Fatalf("live SearchPlaces failed: %+v %v", places, err)
	}
	state, err := c.SeaState(ctx, places[0])
	if err != nil || state.Place.ID != places[0].ID {
		t.Fatalf("live SeaState failed: %+v %v", state, err)
	}
	daily, err := c.DailyForecast(ctx, places[0], 3)
	if err != nil || len(daily.Days) == 0 {
		t.Fatalf("live DailyForecast failed: %+v %v", daily, err)
	}
	hourly, err := c.HourlyWaves(ctx, places[0], 24)
	if err != nil || len(hourly.Hours) == 0 {
		t.Fatalf("live HourlyWaves failed: %+v %v", hourly, err)
	}
	stations, err := c.Stations(ctx, "WAVE", true)
	if err != nil || len(stations) == 0 {
		t.Fatalf("live Stations failed: %+v %v", stations, err)
	}
	obs, err := c.StationObservation(ctx, stations[0].ID, []string{"WAVE"})
	if err != nil || obs.StationID != stations[0].ID {
		t.Fatalf("live StationObservation(%d) failed: %+v %v", stations[0].ID, obs, err)
	}
}
