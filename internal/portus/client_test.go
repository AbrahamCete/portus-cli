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
			_, _ = w.Write([]byte(`{"id":712018014,"nombre":"Puerto Barcelona","modelo":"portus","latitud":41.338,"longitud":2.177,"region":"Med"}`))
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

func TestPR348ReviewRegressions(t *testing.T) {
	ctx := context.Background()
	barcelona := Place{ID: 17120, Name: "Barcelona", Type: PlaceTypeHarbor}
	fixedNow := time.Date(2026, 12, 17, 12, 30, 0, 0, time.UTC)

	t.Run("Blocking1 invalid or empty model returns UpstreamError without calling predData", func(t *testing.T) {
		cases := []struct {
			name   string
			modelo string
		}{
			{name: "empty model", modelo: ""},
			{name: "whitespace model", modelo: "   "},
			{name: "slash in model", modelo: "bad/value"},
			{name: "path traversal model", modelo: "../other"},
			{name: "space in model", modelo: "portus v2"},
			{name: "overlong model", modelo: strings.Repeat("a", 41)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var predCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/puntosMalla/") {
						payload, _ := json.Marshal(map[string]any{
							"id":     712018014,
							"nombre": "Puerto Barcelona",
							"modelo": tc.modelo,
						})
						_, _ = w.Write(payload)
						return
					}
					if strings.HasPrefix(r.URL.Path, "/predData/") {
						predCalls.Add(1)
					}
					w.WriteHeader(http.StatusNotFound)
				}))
				defer srv.Close()

				c := NewClient(WithPortusBaseURL(srv.URL), WithHTTPClient(srv.Client()), WithRetryDelay(0), WithNow(func() time.Time { return fixedNow }))
				_, err := c.HourlyWaves(ctx, barcelona, 12)
				var ue *UpstreamError
				if !errors.As(err, &ue) {
					t.Fatalf("expected *UpstreamError for modelo=%q, got %T (%v)", tc.modelo, err, err)
				}
				if predCalls.Load() != 0 {
					t.Fatalf("must not request /predData when modelo=%q is invalid, got %d calls", tc.modelo, predCalls.Load())
				}
			})
		}
	})

	t.Run("Blocking2 missing or null estado never fabricates state_code 0 or active true", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[
				{"id":1001,"nombre":"Active Buoy","estado":0,"disponible":true,"boya":true},
				{"id":1002,"nombre":"Inactive State 1","estado":1,"disponible":true,"boya":true},
				{"id":1003,"nombre":"Null Estado Buoy","estado":null,"disponible":true,"boya":true},
				{"id":1004,"nombre":"Absent Estado Buoy","disponible":true,"boya":true},
				{"id":1005,"nombre":"Unavailable Zero Buoy","estado":0,"disponible":false,"boya":true}
			]`))
		}))
		defer srv.Close()

		c := NewClient(WithPortusBaseURL(srv.URL), WithHTTPClient(srv.Client()), WithRetryDelay(0))
		all, err := c.Stations(ctx, "WAVE", false)
		if err != nil {
			t.Fatalf("Stations(activeOnly=false) failed: %v", err)
		}
		if len(all) != 5 {
			t.Fatalf("expected 5 stations, got %d", len(all))
		}

		byID := map[int]Station{}
		for _, st := range all {
			byID[st.ID] = st
		}

		cases := []struct {
			name          string
			id            int
			wantActive    bool
			wantHasState  bool
			wantStateCode float64
		}{
			{name: "estado 0 disponible true", id: 1001, wantActive: true, wantHasState: true, wantStateCode: 0},
			{name: "estado 1 disponible true", id: 1002, wantActive: false, wantHasState: true, wantStateCode: 1},
			{name: "estado null disponible true", id: 1003, wantActive: false, wantHasState: false},
			{name: "estado absent disponible true", id: 1004, wantActive: false, wantHasState: false},
			{name: "estado 0 disponible false", id: 1005, wantActive: false, wantHasState: true, wantStateCode: 0},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				st := byID[tc.id]
				if st.Active != tc.wantActive {
					t.Fatalf("station %d Active=%v, want %v", tc.id, st.Active, tc.wantActive)
				}
				rawJSON, err := json.Marshal(st)
				if err != nil {
					t.Fatalf("marshal failed: %v", err)
				}
				var obj map[string]any
				if err := json.Unmarshal(rawJSON, &obj); err != nil {
					t.Fatalf("unmarshal failed: %v", err)
				}
				val, hasState := obj["state_code"]
				if hasState != tc.wantHasState {
					t.Fatalf("station %d JSON state_code present=%v (raw=%s), want %v", tc.id, hasState, string(rawJSON), tc.wantHasState)
				}
				if tc.wantHasState && val.(float64) != tc.wantStateCode {
					t.Fatalf("station %d JSON state_code=%v, want %v", tc.id, val, tc.wantStateCode)
				}
			})
		}

		active, err := c.Stations(ctx, "WAVE", true)
		if err != nil {
			t.Fatalf("Stations(activeOnly=true) failed: %v", err)
		}
		if len(active) != 1 || active[0].ID != 1001 {
			t.Fatalf("Stations(activeOnly=true) must return only station 1001, got %+v", active)
		}
	})

	t.Run("Blocking3 unparseable tides return UpstreamError instead of empty tides", func(t *testing.T) {
		cases := []struct {
			name  string
			entry RawDailyEntry
		}{
			{
				name: "ISO date instead of unix epoch",
				entry: RawDailyEntry{
					HighTide1Date:  "2026-12-17 10:00:00",
					HighTide1Level: NullableFloat{Value: 0.25, Valid: true},
					WaveHeightM:    NullableFloat{Value: 0.76, Valid: true},
				},
			},
			{
				name: "garbage tide date string",
				entry: RawDailyEntry{
					LowTide1Date:  "not-a-timestamp",
					LowTide1Level: NullableFloat{Value: 0.05, Valid: true},
					WindSpeedKmh:  NullableFloat{Value: 18.0, Valid: true},
				},
			},
			{
				name: "negative tide epoch",
				entry: RawDailyEntry{
					HighTide2Date:  "-100",
					HighTide2Level: NullableFloat{Value: 0.15, Valid: true},
					WaveHeightM:    NullableFloat{Value: 0.5, Valid: true},
				},
			},
			{
				name: "valid tide date with missing/None level",
				entry: RawDailyEntry{
					HighTide1Date:  "1797512400",
					HighTide1Level: NullableFloat{Valid: false},
					WaveHeightM:    NullableFloat{Value: 0.76, Valid: true},
				},
			},
			{
				name: "sentinel date 0 with numeric level",
				entry: RawDailyEntry{
					HighTide2Date:  "0",
					HighTide2Level: NullableFloat{Value: 0.185, Valid: true},
					WaveHeightM:    NullableFloat{Value: 0.76, Valid: true},
				},
			},
			{
				name: "overflowing tide level",
				entry: RawDailyEntry{
					HighTide1Date:  "1797512400",
					HighTide1Level: NullableFloat{Value: 1e308, Valid: true},
					WaveHeightM:    NullableFloat{Value: 0.76, Valid: true},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := map[string][]RawDailyEntry{"1797465600": {tc.entry}}
				_, err := NormalizeDailyForecast(raw, 3)
				if !errors.As(err, new(*UpstreamError)) {
					t.Fatalf("expected *UpstreamError for %s, got %T (%v)", tc.name, err, err)
				}
			})
		}

		// Known live sentinel ("0" / "None") and omitted empty sentinel ("", invalid) remain valid.
		validRaw := map[string][]RawDailyEntry{
			"1797465600": {{
				HighTide1Date:  "1797512400",
				HighTide1Level: NullableFloat{Value: 0.185, Valid: true},
				HighTide2Date:  "0",
				HighTide2Level: NullableFloat{Valid: false},
				LowTide1Date:   "1797476400",
				LowTide1Level:  NullableFloat{Value: 0.013, Valid: true},
				LowTide2Date:   "",
				LowTide2Level:  NullableFloat{Valid: false},
				WaveHeightM:    NullableFloat{Value: 0.76, Valid: true},
			}},
		}
		days, err := NormalizeDailyForecast(validRaw, 3)
		if err != nil || len(days) != 1 || len(days[0].Tides) != 2 {
			t.Fatalf("valid live tide sentinels should succeed with 2 tides, got days=%+v err=%v", days, err)
		}
	})

	t.Run("Optional1 exit 3 strictly for affirmative absence; upstream errors return UpstreamError", func(t *testing.T) {
		// SIMO GENERAL_ERROR on SeaState and DailyForecast -> UpstreamError.
		simoErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/seastate/harbor/17120/extended", "/seastate/harbor/17120/daily_extended":
				_, _ = w.Write([]byte(`{"status":-1,"content":["GENERAL_ERROR"]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer simoErrSrv.Close()

		cSimo := NewClient(WithSimoBaseURL(simoErrSrv.URL), WithHTTPClient(simoErrSrv.Client()), WithRetryDelay(0))
		if _, err := cSimo.SeaState(ctx, barcelona); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("SIMO GENERAL_ERROR on SeaState must return *UpstreamError, got %T (%v)", err, err)
		}
		if _, err := cSimo.DailyForecast(ctx, barcelona, 3); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("SIMO GENERAL_ERROR on DailyForecast must return *UpstreamError, got %T (%v)", err, err)
		}
		if _, err := cSimo.SeaState(ctx, Place{ID: 88888, Name: "Other", Type: PlaceTypeHarbor}); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("HTTP 404 on SeaState must return *UpstreamError, got %T (%v)", err, err)
		}

		// Portus malformed grid point id<=0, empty predData [], empty/null/{} station observation, and HTTP 404 -> UpstreamError.
		// Live inactive station {"fecha":null,"datos":[]} -> NotFoundError.
		portusCasesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/puntosMalla/nearest/Wana/1":
				_, _ = w.Write([]byte(`{"id":0,"modelo":"portus"}`))
			case "/puntosMalla/nearest/Wana/2":
				_, _ = w.Write([]byte(`{"id":712018014,"modelo":"portus"}`))
			case "/predData/portus/WAVE/712018014":
				_, _ = w.Write([]byte(`[]`))
			case "/lastData/station/2001":
				_, _ = w.Write([]byte(``))
			case "/lastData/station/2002":
				_, _ = w.Write([]byte(`null`))
			case "/lastData/station/2003":
				_, _ = w.Write([]byte(`{}`))
			case "/lastData/station/2004":
				_, _ = w.Write([]byte(`{"fecha":null,"datos":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer portusCasesSrv.Close()

		cPortus := NewClient(WithPortusBaseURL(portusCasesSrv.URL), WithHTTPClient(portusCasesSrv.Client()), WithRetryDelay(0))
		if _, err := cPortus.HourlyWaves(ctx, Place{ID: 1, Name: "P1", Type: PlaceTypeHarbor}, 12); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("grid point id<=0 must return *UpstreamError, got %T (%v)", err, err)
		}
		if _, err := cPortus.HourlyWaves(ctx, Place{ID: 2, Name: "P2", Type: PlaceTypeHarbor}, 12); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("empty predData [] must return *UpstreamError, got %T (%v)", err, err)
		}
		if _, err := cPortus.HourlyWaves(ctx, Place{ID: 3, Name: "P3", Type: PlaceTypeHarbor}, 12); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("HTTP 404 on nearest grid point must return *UpstreamError, got %T (%v)", err, err)
		}
		for _, sid := range []int{2001, 2002, 2003, 2099} {
			if _, err := cPortus.StationObservation(ctx, sid, []string{"WAVE"}); !errors.As(err, new(*UpstreamError)) {
				t.Fatalf("station %d malformed/empty/404 response must return *UpstreamError, got %T (%v)", sid, err, err)
			}
		}
		if _, err := cPortus.StationObservation(ctx, 2004, []string{"WAVE"}); !errors.As(err, new(*NotFoundError)) {
			t.Fatalf("inactive station {fecha:null,datos:[]} must return *NotFoundError, got %T (%v)", err, err)
		}
	})

	t.Run("Optional2 empty stations array returns UpstreamError like Places", func(t *testing.T) {
		emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[]`))
		}))
		defer emptySrv.Close()

		cEmpty := NewClient(WithPortusBaseURL(emptySrv.URL), WithHTTPClient(emptySrv.Client()), WithRetryDelay(0))
		if _, err := cEmpty.Stations(ctx, "WAVE", false); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("empty stations [] must return *UpstreamError, got %T (%v)", err, err)
		}

		// Non-empty catalog with 0 active stations still returns empty slice cleanly for activeOnly=true.
		inactiveOnlySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[{"id":1102,"nombre":"Boya Pasajes","estado":3,"disponible":false,"boya":true}]`))
		}))
		defer inactiveOnlySrv.Close()

		cInactive := NewClient(WithPortusBaseURL(inactiveOnlySrv.URL), WithHTTPClient(inactiveOnlySrv.Client()), WithRetryDelay(0))
		active, err := cInactive.Stations(ctx, "WAVE", true)
		if err != nil || len(active) != 0 {
			t.Fatalf("non-empty catalog with 0 active stations must return empty slice without error, got %+v %v", active, err)
		}

		// Live WIND station 4419 carries nombre: null; keep it without failing the catalog, while rejecting id <= 0.
		nullNameSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/WIND") {
				_, _ = w.Write([]byte(`[{"id":4419,"nombre":null,"estado":3,"disponible":false,"meteorologica":true}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":0,"nombre":"Invalid","estado":0,"disponible":true}]`))
		}))
		defer nullNameSrv.Close()
		cNullName := NewClient(WithPortusBaseURL(nullNameSrv.URL), WithHTTPClient(nullNameSrv.Client()), WithRetryDelay(0))
		windSt, err := cNullName.Stations(ctx, "WIND", false)
		if err != nil || len(windSt) != 1 || windSt[0].ID != 4419 || windSt[0].Name != "" {
			t.Fatalf("station with nombre:null should parse with empty Name, got %+v %v", windSt, err)
		}
		if _, err := cNullName.Stations(ctx, "WAVE", false); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("station with id<=0 must return *UpstreamError, got %T (%v)", err, err)
		}
	})

	t.Run("Optional3 unparseable timestamps return UpstreamError instead of stripping time fields", func(t *testing.T) {
		// StationObservation with unparseable fecha.
		badObs := RawStationObservation{
			Fecha: "17/12/2026 11:00",
			Datos: []RawStationMetric{
				{ID: 13, NombreColumna: "hm0", Valor: NullableFloat{Value: 162, Valid: true}, Factor: NullableFloat{Value: 100, Valid: true}, Variable: "WAVE"},
			},
		}
		if _, err := NormalizeStationObservation(1103, badObs); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("unparseable observation fecha must return *UpstreamError, got %T (%v)", err, err)
		}

		// SeaState with unparseable component date.
		badSeaStateCases := []struct {
			name string
			raw  rawSimoExtended
		}{
			{
				name: "bad swell date",
				raw:  rawSimoExtended{Swell: []rawSwell{{Date: "2026-12-17", Hm0: NullableFloat{Value: 0.6, Valid: true}}}},
			},
			{
				name: "bad wind date",
				raw:  rawSimoExtended{Wind: []rawWind{{Date: "not-epoch", VvMd: NullableFloat{Value: 12.0, Valid: true}}}},
			},
			{
				name: "negative level date",
				raw:  rawSimoExtended{Level: []rawLevel{{Date: "-5", Nivel: NullableFloat{Value: 0.2, Valid: true}}}},
			},
		}
		for _, tc := range badSeaStateCases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := normalizeSeaState(barcelona, tc.raw); !errors.As(err, new(*UpstreamError)) {
					t.Fatalf("unparseable sea-state date (%s) must return *UpstreamError, got %T (%v)", tc.name, err, err)
				}
			})
		}

		// Stations with unparseable maxFechaAna.
		badStSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[{"id":1103,"nombre":"Bilbao","estado":0,"disponible":true,"maxFechaAna":"not-a-date"}]`))
		}))
		defer badStSrv.Close()
		cBadSt := NewClient(WithPortusBaseURL(badStSrv.URL), WithHTTPClient(badStSrv.Client()), WithRetryDelay(0))
		if _, err := cBadSt.Stations(ctx, "WAVE", false); !errors.As(err, new(*UpstreamError)) {
			t.Fatalf("unparseable station maxFechaAna must return *UpstreamError, got %T (%v)", err, err)
		}
	})

	t.Run("Proactive ValidateBaseURL canonicalizes lowercase and loopback bypasses HTTP_PROXY", func(t *testing.T) {
		got, err := ValidateBaseURL("PORTUS_BASE_URL", "HTTP://LOCALHOST:8080/", true)
		if err != nil || got != "http://localhost:8080" {
			t.Fatalf("expected canonical lowercase http://localhost:8080, got %q err=%v", got, err)
		}
		for _, bad := range []string{
			"http://localhost:8080?",
			"http://localhost:8080#",
			"http://localhost:",
			"http://::1:8080",
			"http://localho\u017ft:8080",
		} {
			if _, err := ValidateBaseURL("PORTUS_BASE_URL", bad, true); !errors.As(err, new(*ValidationError)) {
				t.Fatalf("ValidateBaseURL(%q) expected *ValidationError, got %v", bad, err)
			}
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[{"id":17120,"nombre":"Barcelona","tipoUbicacion":"Puerto"}]`))
		}))
		defer srv.Close()

		t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
		t.Setenv("http_proxy", "http://127.0.0.1:1")
		t.Setenv("NO_PROXY", "")
		t.Setenv("no_proxy", "")

		// Use localhost URL derived from httptest server port with default http client (no WithHTTPClient).
		u, _ := url.Parse(srv.URL)
		localhostURL := "http://localhost:" + u.Port()
		c := NewClient(WithPortusBaseURL(localhostURL), WithRetryDelay(0))
		places, err := c.Places(ctx)
		if err != nil || len(places) != 1 {
			t.Fatalf("loopback request should bypass HTTP_PROXY and succeed, got places=%+v err=%v", places, err)
		}
	})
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
	for _, v := range ValidVariables {
		allSt, err := c.Stations(ctx, v, false)
		if err != nil || len(allSt) == 0 {
			t.Fatalf("live Stations(%s) failed: len=%d err=%v", v, len(allSt), err)
		}
	}
	stations, err := c.Stations(ctx, "WAVE", true)
	if err != nil || len(stations) == 0 {
		t.Fatalf("live Stations(WAVE, activeOnly=true) failed: %+v %v", stations, err)
	}
	obs, err := c.StationObservation(ctx, stations[0].ID, []string{"WAVE"})
	if err != nil || obs.StationID != stations[0].ID {
		t.Fatalf("live StationObservation(%d) failed: %+v %v", stations[0].ID, obs, err)
	}
}
