package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("no space left on device")
}

func newTestServers(t *testing.T) (*httptest.Server, *httptest.Server) {
	t.Helper()
	portusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ubicaciones/":
			_, _ = w.Write([]byte(`[
				{"id":17120,"nombre":"Barcelona","tipoUbicacion":"Puerto","latitud":41.35,"longitud":2.17,"region":"Med","subZona":7},
				{"id":27112,"nombre":"Barcelona","tipoUbicacion":"Localidad","latitud":41.38,"longitud":2.17,"region":"Med","subZona":7},
				{"id":31102,"nombre":"La Concha \u001b[31m\u202e(Donostia)\u202c\u001b[0m\u2028Line2","tipoUbicacion":"Playa","latitud":43.31,"longitud":-1.99,"region":"Atl","subZona":1}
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
				{"fecha":"2026-12-17 00:00:00.0","tipoDato":"Analisis","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.25"},{"nombreParametro":"Tp(s)","variableParametro":"Mar total","valor":"4.2"},{"nombreParametro":"Vv(m/s)","variableParametro":"VIENTO","valor":"2.5"}]},
				{"fecha":"2026-12-17 13:00:00.0","tipoDato":"Prediccion","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.30"}]}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	simoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/seastate/harbor/17120/extended":
			_, _ = w.Write([]byte(`{"AirTemp":[{"date":"1797508800","station":"2798","ta":"15.29"}],"temperature":[{"date":"1797505200","station":"1731","ts":"15.6"}],"level":[{"date":"1797510420","nivel":"0.245","station":"3758"}],"swell":[{"tm":"3.5","dmd":"180.0","hm0":"0.61","tp":"4.9","station":"1731","date":"1797505200"}],"wind":[{"date":"1797508800","station":"2798","dv_md":"332","vv_md":"12.672"}],"alert":[{"surf":"1","seaLevel":"1","wind":"1","combined":"1"}]}`))
		case "/seastate/city/27112/extended":
			_, _ = w.Write([]byte(`{"swell":[{"tm":"3.5","date":"1797505200"}]}`))
		case "/seastate/harbor/17120/daily_extended":
			_, _ = w.Write([]byte(`{"1797465600":[{"high_tide1_date":"1797512400","high_tide1_level":"0.185","low_tide1_date":"1797476400","low_tide1_level":"0.013","high_tide2_date":"0","high_tide2_level":"None","low_tide2_date":"0","low_tide2_level":"None","mt_hm0":"0.76","vv_imd":"23.868","vv_dmd":"318","alert_surf":"1","alert_wind":"2"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(portusSrv.Close)
	t.Cleanup(simoSrv.Close)
	return portusSrv, simoSrv
}

func runTestCLI(t *testing.T, portusSrv, simoSrv *httptest.Server, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	fixedNow := time.Date(2026, 12, 17, 12, 30, 0, 0, time.UTC)
	client := portus.NewClient(
		portus.WithPortusBaseURL(portusSrv.URL),
		portus.WithSimoBaseURL(simoSrv.URL),
		portus.WithHTTPClient(portusSrv.Client()),
		portus.WithRetryDelay(0),
		portus.WithNow(func() time.Time { return fixedNow }),
	)
	app := &App{
		Version: "0.1.0-test",
		Client:  client,
		Stdin:   strings.NewReader(""),
		Stdout:  &stdout,
		Stderr:  &stderr,
		RunMCP: func(ctx context.Context, c *portus.Client, in io.Reader, out io.Writer) error {
			_, _ = io.WriteString(out, "mcp-ok\n")
			return nil
		},
	}
	code := app.Run(context.Background(), args)
	return code, stdout.String(), stderr.String()
}

func TestCLICommandsAndAuditRegressions(t *testing.T) {
	pSrv, sSrv := newTestServers(t)

	t.Run("places JSON and human ANSI + Unicode BiDi sanitization (L6)", func(t *testing.T) {
		code, out, errOut := runTestCLI(t, pSrv, sSrv, "places", "--search", "concha", "--type", "playa")
		if code != ExitOK || errOut != "" {
			t.Fatalf("code=%d err=%q out=%q", code, errOut, out)
		}
		var resp struct {
			Count  int            `json:"count"`
			Places []portus.Place `json:"places"`
		}
		if err := json.Unmarshal([]byte(out), &resp); err != nil || resp.Count != 1 {
			t.Fatalf("unexpected JSON: %v out=%q", err, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "places", "--search", "concha", "--human")
		if code != ExitOK || errOut != "" {
			t.Fatalf("human places failed: code=%d err=%q", code, errOut)
		}
		if strings.ContainsAny(out, "\x1b\u202e\u202c\u2028") {
			t.Fatalf("ANSI or Unicode BiDi/line-sep leaked into human output: %q", out)
		}
		if !strings.Contains(out, "La Concha (Donostia) Line2") {
			t.Fatalf("expected sanitized place name in output: %q", out)
		}
	})

	t.Run("status renders mean period alone (L9) and SIMO wind/level references (H1, H2)", func(t *testing.T) {
		code, out, errOut := runTestCLI(t, pSrv, sSrv, "status", "27112", "--human")
		if code != ExitOK || errOut != "" || !strings.Contains(out, "Tm 3.5 s") {
			t.Fatalf("L9 mean-period-only row missing in human output: code=%d err=%q out=%q", code, errOut, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "status", "17120", "--human")
		if code != ExitOK || errOut != "" || !strings.Contains(out, "SIMO raw") || !strings.Contains(out, "station 3758") {
			t.Fatalf("H1/H2 labels missing in human output: code=%d err=%q out=%q", code, errOut, out)
		}
	})

	t.Run("hourly defaults to future hours and supports --all (H3)", func(t *testing.T) {
		code, out, errOut := runTestCLI(t, pSrv, sSrv, "hourly", "17120", "--hours", "12")
		if code != ExitOK || errOut != "" {
			t.Fatalf("hourly failed: code=%d err=%q", code, errOut)
		}
		var hw portus.HourlyWaves
		if err := json.Unmarshal([]byte(out), &hw); err != nil || len(hw.Hours) != 1 {
			t.Fatalf("expected 1 future hour by default, got %v out=%q", err, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "hourly", "17120", "--hours", "12", "--all")
		if code != ExitOK || errOut != "" {
			t.Fatalf("hourly --all failed: code=%d err=%q", code, errOut)
		}
		if err := json.Unmarshal([]byte(out), &hw); err != nil || len(hw.Hours) != 2 || !hw.IncludesPast {
			t.Fatalf("expected 2 hours with --all, got %v out=%q", err, out)
		}
	})

	t.Run("strict flag parsing rejects missing value before another flag or -- (L5)", func(t *testing.T) {
		for _, args := range [][]string{
			{"places", "--search", "--human"},
			{"places", "--search", "--", "--human"},
		} {
			code, _, _ := runTestCLI(t, pSrv, sSrv, args...)
			if code != ExitUsage {
				t.Fatalf("args %v: got exit %d, want ExitUsage (2)", args, code)
			}
		}
		// --human --human=false --bogus must emit JSON error (last --human wins).
		code, _, errOut := runTestCLI(t, pSrv, sSrv, "places", "--human", "--human=false", "--bogus")
		if code != ExitUsage || !strings.HasPrefix(strings.TrimSpace(errOut), "{") {
			t.Fatalf("expected JSON error when --human=false overrides --human: code=%d err=%q", code, errOut)
		}
	})

	t.Run("stdout write failure returns non-zero exit 1 (M13)", func(t *testing.T) {
		var stderr bytes.Buffer
		app := &App{
			Version: "0.1.0-test",
			Stdin:   strings.NewReader(""),
			Stdout:  failingWriter{},
			Stderr:  &stderr,
		}
		if code := app.Run(context.Background(), []string{"version"}); code != ExitUpstream || stderr.Len() == 0 {
			t.Fatalf("expected ExitUpstream on stdout write failure, got code=%d stderr=%q", code, stderr.String())
		}
	})

	t.Run("PR348 upstream errors return exit 1 and stations --active excludes null estado", func(t *testing.T) {
		errPortus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ubicaciones/":
				_, _ = w.Write([]byte(`[{"id":17120,"nombre":"Barcelona","tipoUbicacion":"Puerto"}]`))
			case "/puntosMalla/nearest/Wana/17120":
				_, _ = w.Write([]byte(`{"id":712018014,"nombre":"Puerto Barcelona","modelo":""}`))
			case "/estaciones/hist/WAVE":
				_, _ = w.Write([]byte(`[
					{"id":1103,"nombre":"Bilbao","estado":0,"disponible":true,"boya":true},
					{"id":1104,"nombre":"Null Estado","estado":null,"disponible":true,"boya":true},
					{"id":1105,"nombre":"Missing Estado","disponible":true,"boya":true}
				]`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer errPortus.Close()

		errSimo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/seastate/harbor/17120/extended":
				_, _ = w.Write([]byte(`{"status":-1,"content":["GENERAL_ERROR"]}`))
			case "/seastate/harbor/17120/daily_extended":
				_, _ = w.Write([]byte(`{"1797465600":[{"high_tide1_date":"2026-12-17 10:00:00","high_tide1_level":"0.25","mt_hm0":"0.76"}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer errSimo.Close()

		if code, _, _ := runTestCLI(t, errPortus, errSimo, "status", "17120"); code != ExitUpstream {
			t.Fatalf("SIMO GENERAL_ERROR must return ExitUpstream (1), got %d", code)
		}
		if code, _, _ := runTestCLI(t, errPortus, errSimo, "forecast", "17120", "--human"); code != ExitUpstream {
			t.Fatalf("unparseable tide date must return ExitUpstream (1), got %d", code)
		}
		if code, _, _ := runTestCLI(t, errPortus, errSimo, "hourly", "17120"); code != ExitUpstream {
			t.Fatalf("empty grid model must return ExitUpstream (1), got %d", code)
		}
		code, out, errOut := runTestCLI(t, errPortus, errSimo, "stations", "--var", "WAVE", "--active")
		if code != ExitOK || errOut != "" {
			t.Fatalf("stations --active failed: code=%d err=%q", code, errOut)
		}
		var resp struct {
			Count    int              `json:"count"`
			Stations []portus.Station `json:"stations"`
		}
		if err := json.Unmarshal([]byte(out), &resp); err != nil || resp.Count != 1 || resp.Stations[0].ID != 1103 {
			t.Fatalf("stations --active must exclude null/missing estado, got count=%d stations=%+v err=%v", resp.Count, resp.Stations, err)
		}
	})
}
