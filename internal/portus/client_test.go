package portus

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	t.Run("FoldText handles NFC and NFD decomposed Unicode identically (L7)", func(t *testing.T) {
		nfc := FoldText("A Coruña")
		nfd := FoldText("A Corun\u0303a")
		if nfc != "a coruna" || nfd != nfc {
			t.Fatalf("NFC=%q NFD=%q must both fold to 'a coruna'", nfc, nfd)
		}
	})

	t.Run("DailyForecast omits placeholder None/0 tides, uses UTC, and skips empty days before limiting (M4, M5)", func(t *testing.T) {
		raw := map[string][]RawDailyEntry{
			"1797379200": {}, // empty day must be skipped BEFORE maxDays truncation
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
		days, err := NormalizeDailyForecast(raw, 1)
		if err != nil {
			t.Fatalf("NormalizeDailyForecast failed: %v", err)
		}
		if len(days) != 1 || len(days[0].Tides) != 2 {
			t.Fatalf("expected 1 usable day with 2 UTC tides, got %+v", days)
		}
		if !strings.HasSuffix(days[0].Tides[0].Timestamp, "Z") {
			t.Fatalf("tides must be explicit UTC RFC3339, got %q", days[0].Tides[0].Timestamp)
		}
		if days[0].WindDirConvention != WindConventionSIMORaw {
			t.Fatalf("expected SIMO wind convention label, got %q", days[0].WindDirConvention)
		}
	})

	t.Run("StationObservation separates lat/lon, validates factor, rejects overflow/conflicts, and fails on coords-only (M1, M2, M13)", func(t *testing.T) {
		raw := RawStationObservation{
			Fecha: "2026-12-17 11:00:00.0",
			Datos: []RawStationMetric{
				{ID: 13, NombreParametro: "Altura Signif. del Oleaje", NombreColumna: "hm0", Valor: NullableFloat{Value: 162, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Unidad: "m", Variable: "WAVE"},
				{ID: 34, NombreParametro: "Periodo de Pico", NombreColumna: "tp", Valor: NullableFloat{Value: 1240, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Unidad: "s", Variable: "WAVE"},
				{ID: 21, NombreParametro: "Dir", NombreColumna: "dmd_p", Valor: NullableFloat{Valid: false}, Factor: NullableFloat{Value: 1, Valid: true}, Unidad: "deg", Variable: "WAVE"},
				{ID: 99, NombreParametro: "Faulty", NombreColumna: "bad", Valor: NullableFloat{Value: 500, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Unidad: "m", Variable: "WAVE", Averia: true},
				{ID: 55, NombreParametro: "ZeroFactor", NombreColumna: "zf", Valor: NullableFloat{Value: 162, Valid: true}, Factor: NullableFloat{Value: 0, Valid: true}, Unidad: "m", Variable: "WAVE"},
				{ID: 56, NombreParametro: "NegFactor", NombreColumna: "nf", Valor: NullableFloat{Value: 162, Valid: true}, Factor: NullableFloat{Value: -100, Valid: true}, Unidad: "m", Variable: "WAVE"},
				{ID: 18, NombreParametro: "Latitud", NombreColumna: "lat", Valor: NullableFloat{Value: 4340, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Unidad: "º", Variable: ""},
				{ID: 19, NombreParametro: "Longitud", NombreColumna: "lon", Valor: NullableFloat{Value: -313, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Unidad: "º", Variable: ""},
			},
		}
		obs, err := NormalizeStationObservation(1103, raw)
		if err != nil {
			t.Fatalf("NormalizeStationObservation failed: %v", err)
		}
		if len(obs.Readings) != 2 || obs.Readings[0].Value != 1.62 || obs.Readings[1].Value != 12.4 {
			t.Fatalf("unexpected readings: %+v", obs.Readings)
		}
		if obs.Latitude == nil || *obs.Latitude != 43.4 || obs.Longitude == nil || *obs.Longitude != -3.13 {
			t.Fatalf("coordinates should be separated onto StationObservation: %+v", obs)
		}

		// Coordinates alone must return *NotFoundError (M1).
		coordsOnly := RawStationObservation{
			Datos: []RawStationMetric{
				{ID: 18, NombreColumna: "lat", Valor: NullableFloat{Value: 4340, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Variable: ""},
			},
		}
		if _, err := NormalizeStationObservation(1103, coordsOnly); !errors.As(err, new(*NotFoundError)) {
			t.Fatalf("coords-only observation must return *NotFoundError, got %T (%v)", err, err)
		}

		// Overflow after rounding must return *UpstreamError (M13).
		overflow := RawStationObservation{
			Fecha: "2026-12-17 11:00:00.0",
			Datos: []RawStationMetric{
				{ID: 13, NombreColumna: "hm0", Valor: NullableFloat{Value: 1e308, Valid: true}, Factor: NullableFloat{Value: 1, Valid: true}, Variable: "WAVE"},
			},
		}
		if _, err := NormalizeStationObservation(1103, overflow); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("overflowing reading must return *UpstreamError, got %T (%v)", err, err)
		}

		// Conflicting duplicate IDs must fail rather than arbitrarily picking one (M2).
		conflict := RawStationObservation{
			Fecha: "2026-12-17 11:00:00.0",
			Datos: []RawStationMetric{
				{ID: 13, NombreColumna: "hm0", Valor: NullableFloat{Value: 162, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Variable: "WAVE"},
				{ID: 13, NombreColumna: "hm0", Valor: NullableFloat{Value: 350, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Variable: "WAVE"},
			},
		}
		if _, err := NormalizeStationObservation(1103, conflict); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("conflicting duplicate reading must return *UpstreamError, got %T (%v)", err, err)
		}
	})

	t.Run("DST autumn repeated hour sorts strictly by UTC instant (M4)", func(t *testing.T) {
		entries := []rawPredEntry{
			{Fecha: "2026-10-25 01:00:00.0", TipoDato: "Prediccion", Datos: []rawPredParam{{NombreParametro: "Hs(m)", VariableParametro: "Mar total", Valor: NullableFloat{Value: 0.90, Valid: true}}}},
			{Fecha: "2026-10-25 00:00:00.0", TipoDato: "Prediccion", Datos: []rawPredParam{{NombreParametro: "Hs(m)", VariableParametro: "Mar total", Valor: NullableFloat{Value: 0.50, Valid: true}}}},
		}
		now := time.Date(2026, 10, 24, 23, 0, 0, 0, time.UTC)
		hw, err := normalizeHourlyWaves(Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor}, rawGridPoint{ID: 1}, "portus", entries, 1, false, now)
		if err != nil {
			t.Fatalf("normalizeHourlyWaves failed: %v", err)
		}
		if len(hw.Hours) != 1 || hw.Hours[0].Timestamp != "2026-10-25T00:00:00Z" || *hw.Hours[0].WaveHeightM != 0.50 {
			t.Fatalf("expected earliest UTC instant first, got %+v", hw.Hours)
		}
	})

	t.Run("canonical origin comparison handles IPv6 and leading-zero ports (L3)", func(t *testing.T) {
		u1, _ := url.Parse("https://[::1]:443/a")
		u2, _ := url.Parse("https://[0:0:0:0:0:0:0:1]:0443/b")
		if !sameOriginHostPort(u1, u2) {
			t.Fatalf("canonical IPv6/port origin comparison should match")
		}
	})
}

func TestClientEndpointsAndAuditRegressions(t *testing.T) {
	portusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ubicaciones/":
			_, _ = w.Write([]byte(`[
				{"id":17120,"nombre":"Barcelona","tipoUbicacion":"Puerto","latitud":41.35,"longitud":2.17,"region":"Med","subZona":7},
				{"id":27112,"nombre":"Barcelona","tipoUbicacion":"Localidad","latitud":41.38,"longitud":2.17,"region":"Med","subZona":7},
				{"id":37149,"nombre":"La Nova Ic&agrave;ria (Barcelona)","tipoUbicacion":"Playa","latitud":41.39,"longitud":2.20,"region":"NoValid","subZona":7},
				{"id":32141,"nombre":"A Concha/Espasante","tipoUbicacion":"Playa","latitud":43.72,"longitud":-7.81,"region":"Atl","subZona":21},
				{"id":12130,"nombre":"A Coruña","tipoUbicacion":"Puerto","latitud":43.36,"longitud":-8.37,"region":"Atl","subZona":21},
				{"id":99900,"nombre":"Unknown Place","tipoUbicacion":"BoyaVirtual","latitud":40.0,"longitud":0.0,"region":"Med","subZona":1}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/estaciones/hist/WAVE":
			_, _ = w.Write([]byte(`[
				{"id":1102,"nombre":"Boya de Pasajes","latitud":43.37,"longitud":-1.89,"estado":3,"disponible":false,"boya":true,"red":{"nombre":"Red costera"}},
				{"id":1103,"nombre":"Boya de Bilbao-Vizcaya","latitud":43.40,"longitud":-3.13,"estado":0,"disponible":true,"boya":true,"red":{"nombre":"Red costera"}}
			]`))
		case r.Method == http.MethodPost && r.URL.Path == "/lastData/station/1103":
			_, _ = w.Write([]byte(`{"fecha":"2026-12-17 11:00:00.0","datos":[{"id":13,"nombreParametro":"Altura Signif. del Oleaje","nombreColumna":"hm0","valor":"162","factor":100.0,"unidad":"m","variable":"WAVE","averia":false}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/puntosMalla/nearest/Wana/17120":
			_, _ = w.Write([]byte(`{"id":712018014,"nombre":"Puerto Barcelona","modelo":"bad/value","latitud":41.338,"longitud":2.177,"region":"Med"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/predData/portus/WAVE/712018014":
			_, _ = w.Write([]byte(`[
				{"fecha":"2026-12-17 00:00:00.0","tipoDato":"Analisis","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.25"},{"nombreParametro":"Hs(m)","variableParametro":"Mar de fondo","valor":"0.02"}]},
				{"fecha":"2026-12-17 11:00:00.0","tipoDato":"Prediccion","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.30"}]},
				{"fecha":"2026-12-17 13:00:00.0","tipoDato":"Prediccion","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.45"},{"nombreParametro":"Tp(s)","variableParametro":"Mar total","valor":"5.1"}]}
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

	fixedNow := time.Date(2026, 12, 17, 12, 30, 0, 0, time.UTC)
	c := NewClient(
		WithPortusBaseURL(portusSrv.URL),
		WithSimoBaseURL(simoSrv.URL),
		WithHTTPClient(portusSrv.Client()),
		WithRetryDelay(0),
		WithNow(func() time.Time { return fixedNow }),
	)
	ctx := context.Background()

	// H1 & H2: Wind convention, SeaLevel station/time/reference preserved.
	state, err := c.SeaState(ctx, Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor})
	if err != nil {
		t.Fatalf("SeaState failed: %v", err)
	}
	if state.WindDirConvention != WindConventionSIMORaw || state.SeaLevelStation != "3758" || state.SeaLevelReference != SeaLevelRefSIMOUnspecified || state.SeaLevelAt == "" {
		t.Fatalf("H1/H2 metadata missing: %+v", state)
	}

	// H3 & L4: Default HourlyWaves filters past & analysis hours and reports actual validated model ("portus").
	hourly, err := c.HourlyWaves(ctx, Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor}, 24)
	if err != nil {
		t.Fatalf("HourlyWaves failed: %v", err)
	}
	if hourly.Model != "portus" || hourly.IncludesPast || len(hourly.Hours) != 1 || hourly.Hours[0].Timestamp != "2026-12-17T13:00:00Z" {
		t.Fatalf("H3/L4 HourlyWaves forward filter failed: %+v", hourly)
	}
	// With includePast=true, all 3 entries (analysis + past + future) are returned.
	hourlyAll, err := c.HourlyWavesWithOptions(ctx, Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor}, 24, true)
	if err != nil || len(hourlyAll.Hours) != 3 || *hourlyAll.Hours[0].WaveHeightM != 0.25 || *hourlyAll.Hours[0].SwellHeightM != 0.02 {
		t.Fatalf("HourlyWavesWithOptions(includePast=true) failed: %+v %v", hourlyAll, err)
	}

	// L4: Unknown place category is never falsely categorized as town.
	unknowns, err := c.SearchPlaces(ctx, "unknown", "localidad", 5)
	if err != nil || len(unknowns) != 0 {
		t.Fatalf("unknown tipoUbicacion must not match localidad: %+v %v", unknowns, err)
	}

	// L2: Mutating returned Place coordinate pointer does not mutate cache.
	p1, err := c.Places(ctx)
	if err != nil || p1[0].Latitude == nil {
		t.Fatalf("Places failed: %v", err)
	}
	*p1[0].Latitude = 99.0
	p2, err := c.Places(ctx)
	if err != nil || *p2[0].Latitude == 99.0 {
		t.Fatalf("cache coordinate pointer was aliased: got %v", *p2[0].Latitude)
	}

	// H4: Base URL with credentials/query/fragment is rejected before any I/O and never leaks secret.
	cBad := NewClient(WithPortusBaseURL("http://user:TOPSECRET@127.0.0.1:8080/api"))
	_, err = cBad.Places(ctx)
	var ve *ValidationError
	if !errors.As(err, &ve) || strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("H4 userinfo must fail with ValidationError without leaking password: %T (%v)", err, err)
	}

	// M5: Structurally empty SIMO payload {"wind":[{}]} fails as UpstreamError.
	emptySimo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"wind":[{}]}`))
	}))
	defer emptySimo.Close()
	cEmpty := NewClient(WithSimoBaseURL(emptySimo.URL), WithHTTPClient(emptySimo.Client()), WithRetryDelay(0))
	if _, err := cEmpty.SeaState(ctx, Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor}); !errors.As(err, new(*UpstreamError)) {
		t.Fatalf("M5 empty wind object must fail as UpstreamError, got %T (%v)", err, err)
	}

	// M6: Redirect loop must stop after 1 chain (5 requests), never retried into 10 requests.
	var loopCalls atomic.Int32
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopCalls.Add(1)
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer loopSrv.Close()
	cLoop := NewClient(WithPortusBaseURL(loopSrv.URL), WithHTTPClient(loopSrv.Client()), WithRetryDelay(0))
	if _, err := cLoop.Places(ctx); err == nil || loopCalls.Load() != maxRedirects {
		t.Fatalf("M6 redirect loop must not retry: calls=%d err=%v", loopCalls.Load(), err)
	}

	// M6: 503 with Retry-After: 120 stops immediately without retrying and preserves RetryAfter.
	var raCalls atomic.Int32
	raSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raCalls.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer raSrv.Close()
	cRA := NewClient(WithPortusBaseURL(raSrv.URL), WithHTTPClient(raSrv.Client()), WithRetryDelay(0))
	_, err = cRA.Places(ctx)
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.RetryAfter != "120" || raCalls.Load() != 1 {
		t.Fatalf("M6 503 with long Retry-After must not retry and must preserve header: calls=%d err=%v", raCalls.Load(), err)
	}

	// L13: Same-origin 302 on POST /lastData must be blocked (never downgraded to bodyless GET).
	var postRedirCalls atomic.Int32
	postRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postRedirCalls.Add(1)
		if r.Method == http.MethodGet {
			t.Error("POST /lastData was downgraded to GET on 302")
		}
		http.Redirect(w, r, "/lastData/station/1103", http.StatusFound)
	}))
	defer postRedirSrv.Close()
	cPostRedir := NewClient(WithPortusBaseURL(postRedirSrv.URL), WithHTTPClient(postRedirSrv.Client()), WithRetryDelay(0))
	if _, err := cPostRedir.StationObservation(ctx, 1103, []string{"WAVE"}); err == nil || postRedirCalls.Load() != 1 {
		t.Fatalf("L13 method-changing redirect on POST must fail without retry: calls=%d err=%v", postRedirCalls.Load(), err)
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
	hourly, err := c.HourlyWaves(ctx, places[0], 12)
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
