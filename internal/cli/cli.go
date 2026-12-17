package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

const defaultCLITimeout = 15 * time.Second

// App wires dependencies for the portus CLI.
type App struct {
	Version string
	Client  *portus.Client
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	RunMCP  func(ctx context.Context, client *portus.Client, in io.Reader, out io.Writer) error
}

// Run parses arguments, executes the selected command, and returns a stable exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	if a.Client == nil {
		a.Client = portus.NewClient()
	}
	if len(args) == 0 {
		a.printUsage(a.Stdout)
		return ExitOK
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "help", "-h", "--help":
		if len(rest) > 1 {
			return writeError(a.Stderr, hasHumanFlag(rest), &portus.ValidationError{Message: "help accepts at most one command name"})
		}
		a.printUsage(a.Stdout)
		return ExitOK
	case "version", "-v", "--version":
		return a.runVersion(rest)
	case "places":
		return a.runPlaces(ctx, rest)
	case "status":
		return a.runStatus(ctx, rest)
	case "forecast":
		return a.runForecast(ctx, rest)
	case "hourly":
		return a.runHourly(ctx, rest)
	case "stations":
		return a.runStations(ctx, rest)
	case "station":
		return a.runStation(ctx, rest)
	case "mcp":
		return a.runMCP(ctx, rest)
	default:
		return writeError(a.Stderr, hasHumanFlag(rest), &portus.ValidationError{
			Message: fmt.Sprintf("unknown command %q (run 'portus help' for usage)", cmd),
		})
	}
}

func (a *App) runVersion(args []string) int {
	fs := newFlagSet("version")
	human := fs.Bool("human", false, "human-readable output")
	pos, helpReq, err := parseFlexibleFlags(fs, args)
	if helpReq {
		a.printUsage(a.Stdout)
		return ExitOK
	}
	if err != nil {
		return writeError(a.Stderr, *human || hasHumanFlag(args), &portus.ValidationError{Message: err.Error()})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "version takes no positional arguments"})
	}
	ver := a.Version
	if ver == "" {
		ver = "dev"
	}
	if *human {
		_, _ = fmt.Fprintf(a.Stdout, "portus %s\n", sanitizeText(ver))
		return ExitOK
	}
	_ = writeJSON(a.Stdout, map[string]string{"name": "portus", "version": ver})
	return ExitOK
}

func (a *App) runPlaces(ctx context.Context, args []string) int {
	fs := newFlagSet("places")
	search := fs.String("search", "", "accent-insensitive place name query")
	placeType := fs.String("type", "", "filter by type: puerto, localidad, playa")
	limit := fs.Int("limit", 25, "maximum number of results (0 for all)")
	human := fs.Bool("human", false, "human-readable output")
	timeout := fs.Duration("timeout", defaultCLITimeout, "request timeout")

	pos, helpReq, err := parseFlexibleFlags(fs, args)
	if helpReq {
		a.printUsage(a.Stdout)
		return ExitOK
	}
	if err != nil {
		return writeError(a.Stderr, *human || hasHumanFlag(args), &portus.ValidationError{Message: err.Error()})
	}
	if *timeout <= 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--timeout must be positive"})
	}
	if len(pos) > 1 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "places accepts at most one positional search query"})
	}
	if len(pos) == 1 {
		if strings.TrimSpace(*search) != "" {
			return writeError(a.Stderr, *human, &portus.ValidationError{Message: "pass either --search or a positional query, not both"})
		}
		*search = pos[0]
	}

	reqCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	places, err := a.Client.SearchPlaces(reqCtx, *search, *placeType, *limit)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	if *human {
		renderPlacesHuman(a.Stdout, places)
		return ExitOK
	}
	_ = writeJSON(a.Stdout, map[string]any{
		"count":  len(places),
		"places": places,
	})
	return ExitOK
}

func (a *App) runStatus(ctx context.Context, args []string) int {
	fs := newFlagSet("status")
	placeType := fs.String("type", "", "disambiguate place type: puerto, localidad, playa")
	human := fs.Bool("human", false, "human-readable output")
	timeout := fs.Duration("timeout", defaultCLITimeout, "request timeout")

	pos, helpReq, err := parseFlexibleFlags(fs, args)
	if helpReq {
		a.printUsage(a.Stdout)
		return ExitOK
	}
	if err != nil {
		return writeError(a.Stderr, *human || hasHumanFlag(args), &portus.ValidationError{Message: err.Error()})
	}
	if *timeout <= 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--timeout must be positive"})
	}
	if len(pos) != 1 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "status requires exactly one <place> argument (name or numeric ID)"})
	}

	reqCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	place, err := a.Client.ResolvePlace(reqCtx, pos[0], *placeType)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	state, err := a.Client.SeaState(reqCtx, place)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	if *human {
		renderSeaStateHuman(a.Stdout, state)
		return ExitOK
	}
	_ = writeJSON(a.Stdout, state)
	return ExitOK
}

func (a *App) runForecast(ctx context.Context, args []string) int {
	fs := newFlagSet("forecast")
	placeType := fs.String("type", "", "disambiguate place type: puerto, localidad, playa")
	days := fs.Int("days", 3, "number of forecast days (1-10)")
	human := fs.Bool("human", false, "human-readable output")
	timeout := fs.Duration("timeout", defaultCLITimeout, "request timeout")

	pos, helpReq, err := parseFlexibleFlags(fs, args)
	if helpReq {
		a.printUsage(a.Stdout)
		return ExitOK
	}
	if err != nil {
		return writeError(a.Stderr, *human || hasHumanFlag(args), &portus.ValidationError{Message: err.Error()})
	}
	if *timeout <= 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--timeout must be positive"})
	}
	if len(pos) != 1 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "forecast requires exactly one <place> argument (name or numeric ID)"})
	}
	if *days <= 0 || *days > 10 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--days must be between 1 and 10"})
	}

	reqCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	place, err := a.Client.ResolvePlace(reqCtx, pos[0], *placeType)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	forecast, err := a.Client.DailyForecast(reqCtx, place, *days)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	if *human {
		renderDailyForecastHuman(a.Stdout, forecast)
		return ExitOK
	}
	_ = writeJSON(a.Stdout, forecast)
	return ExitOK
}

func (a *App) runHourly(ctx context.Context, args []string) int {
	fs := newFlagSet("hourly")
	placeType := fs.String("type", "", "disambiguate place type: puerto, localidad, playa")
	hours := fs.Int("hours", 24, "number of hourly points (1-168)")
	human := fs.Bool("human", false, "human-readable output")
	timeout := fs.Duration("timeout", defaultCLITimeout, "request timeout")

	pos, helpReq, err := parseFlexibleFlags(fs, args)
	if helpReq {
		a.printUsage(a.Stdout)
		return ExitOK
	}
	if err != nil {
		return writeError(a.Stderr, *human || hasHumanFlag(args), &portus.ValidationError{Message: err.Error()})
	}
	if *timeout <= 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--timeout must be positive"})
	}
	if len(pos) != 1 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "hourly requires exactly one <place> argument (name or numeric ID)"})
	}
	if *hours <= 0 || *hours > 168 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--hours must be between 1 and 168"})
	}

	reqCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	place, err := a.Client.ResolvePlace(reqCtx, pos[0], *placeType)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	hourly, err := a.Client.HourlyWaves(reqCtx, place, *hours)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	if *human {
		renderHourlyWavesHuman(a.Stdout, hourly)
		return ExitOK
	}
	_ = writeJSON(a.Stdout, hourly)
	return ExitOK
}

func (a *App) runStations(ctx context.Context, args []string) int {
	fs := newFlagSet("stations")
	variable := fs.String("var", "WAVE", "variable: WAVE, WIND, SEA_LEVEL, WATER_TEMP, CURRENTS, SALINITY")
	active := fs.Bool("active", false, "only active and available stations")
	search := fs.String("search", "", "filter stations by name or network")
	limit := fs.Int("limit", 50, "maximum number of results (0 for all)")
	human := fs.Bool("human", false, "human-readable output")
	timeout := fs.Duration("timeout", defaultCLITimeout, "request timeout")

	pos, helpReq, err := parseFlexibleFlags(fs, args)
	if helpReq {
		a.printUsage(a.Stdout)
		return ExitOK
	}
	if err != nil {
		return writeError(a.Stderr, *human || hasHumanFlag(args), &portus.ValidationError{Message: err.Error()})
	}
	if *timeout <= 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--timeout must be positive"})
	}
	if *limit < 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--limit must be >= 0"})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "stations takes no positional arguments (use --search)"})
	}

	reqCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	stations, err := a.Client.Stations(reqCtx, *variable, *active)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	if q := portus.FoldText(*search); q != "" {
		filtered := make([]portus.Station, 0, len(stations))
		for _, st := range stations {
			if strings.Contains(portus.FoldText(st.Name), q) || strings.Contains(portus.FoldText(st.Network), q) {
				filtered = append(filtered, st)
			}
		}
		stations = filtered
	}
	if *limit > 0 && len(stations) > *limit {
		stations = stations[:*limit]
	}

	normVar, _ := portus.NormalizeVariable(*variable)
	if *human {
		renderStationsHuman(a.Stdout, normVar, stations)
		return ExitOK
	}
	_ = writeJSON(a.Stdout, map[string]any{
		"variable": normVar,
		"count":    len(stations),
		"stations": stations,
	})
	return ExitOK
}

func (a *App) runStation(ctx context.Context, args []string) int {
	fs := newFlagSet("station")
	varsCSV := fs.String("var", "", "comma-separated variables (default: all)")
	human := fs.Bool("human", false, "human-readable output")
	timeout := fs.Duration("timeout", defaultCLITimeout, "request timeout")

	pos, helpReq, err := parseFlexibleFlags(fs, args)
	if helpReq {
		a.printUsage(a.Stdout)
		return ExitOK
	}
	if err != nil {
		return writeError(a.Stderr, *human || hasHumanFlag(args), &portus.ValidationError{Message: err.Error()})
	}
	if *timeout <= 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--timeout must be positive"})
	}
	if len(pos) != 1 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: "station requires exactly one numeric <station-id> argument"})
	}
	stationID, err := strconv.Atoi(strings.TrimSpace(pos[0]))
	if err != nil || stationID <= 0 {
		return writeError(a.Stderr, *human, &portus.ValidationError{Message: fmt.Sprintf("invalid station id %q (must be a positive integer)", pos[0])})
	}

	var vars []string
	if trimmed := strings.TrimSpace(*varsCSV); trimmed != "" {
		for _, part := range strings.Split(trimmed, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				return writeError(a.Stderr, *human, &portus.ValidationError{Message: "--var contains an empty variable entry"})
			}
			vars = append(vars, p)
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	obs, err := a.Client.StationObservation(reqCtx, stationID, vars)
	if err != nil {
		return writeError(a.Stderr, *human, err)
	}
	if *human {
		renderStationObsHuman(a.Stdout, obs)
		return ExitOK
	}
	_ = writeJSON(a.Stdout, obs)
	return ExitOK
}

func (a *App) runMCP(ctx context.Context, args []string) int {
	fs := newFlagSet("mcp")
	pos, helpReq, err := parseFlexibleFlags(fs, args)
	if helpReq {
		a.printUsage(a.Stdout)
		return ExitOK
	}
	if err != nil {
		return writeError(a.Stderr, false, &portus.ValidationError{Message: err.Error()})
	}
	if len(pos) > 0 {
		return writeError(a.Stderr, false, &portus.ValidationError{Message: "mcp takes no positional arguments"})
	}
	if a.RunMCP == nil {
		return writeError(a.Stderr, false, &portus.UpstreamError{Message: "MCP server not wired in this build"})
	}
	if err := a.RunMCP(ctx, a.Client, a.Stdin, a.Stdout); err != nil {
		return writeError(a.Stderr, false, err)
	}
	return ExitOK
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseFlexibleFlags allows flags before or after positional arguments while
// strictly treating every token after "--" as positional.
func parseFlexibleFlags(fs *flag.FlagSet, args []string) ([]string, bool, error) {
	var pos []string
	i := 0
	for i < len(args) {
		tok := args[i]
		if tok == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if tok == "-h" || tok == "--help" {
			return nil, true, nil
		}
		if strings.HasPrefix(tok, "-") && tok != "-" {
			name, hasEq := splitFlagName(tok)
			f := fs.Lookup(name)
			if f == nil {
				return nil, false, fmt.Errorf("unknown flag: %s", tok)
			}
			isBool := isBoolFlag(f)
			if hasEq || isBool {
				if err := fs.Parse([]string{tok}); err != nil {
					return nil, false, err
				}
				i++
				continue
			}
			if i+1 >= len(args) {
				return nil, false, fmt.Errorf("flag needs an argument: %s", tok)
			}
			if err := fs.Parse([]string{tok, args[i+1]}); err != nil {
				return nil, false, err
			}
			i += 2
			continue
		}
		pos = append(pos, tok)
		i++
	}
	return pos, false, nil
}

func splitFlagName(tok string) (string, bool) {
	s := strings.TrimLeft(tok, "-")
	if idx := strings.IndexByte(s, '='); idx >= 0 {
		return s[:idx], true
	}
	return s, false
}

func isBoolFlag(f *flag.Flag) bool {
	type boolFlagger interface {
		IsBoolFlag() bool
	}
	bf, ok := f.Value.(boolFlagger)
	return ok && bf.IsBoolFlag()
}

func hasHumanFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--human" || a == "-human" || a == "--human=true" || a == "-human=true" {
			return true
		}
	}
	return false
}

func (a *App) printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `portus — Puertos del Estado (Portus / SIMO) coastal sea state, tides, wave forecasts, and buoys

Usage:
  portus places [--search <text>] [--type puerto|localidad|playa] [--limit <n>] [--human] [--timeout <d>]
  portus status <place> [--type puerto|localidad|playa] [--human] [--timeout <d>]
  portus forecast <place> [--type puerto|localidad|playa] [--days <1..10>] [--human] [--timeout <d>]
  portus hourly <place> [--type puerto|localidad|playa] [--hours <1..168>] [--human] [--timeout <d>]
  portus stations [--var WAVE|WIND|SEA_LEVEL|WATER_TEMP|CURRENTS|SALINITY] [--active] [--search <text>] [--limit <n>] [--human] [--timeout <d>]
  portus station <station-id> [--var WAVE,WIND,...] [--human] [--timeout <d>]
  portus mcp
  portus version [--human]
  portus help

Notes:
  - Output is JSON by default (stdout); pass --human for terminal tables/summaries.
  - <place> accepts a place name (accent-insensitive) or numeric Portus ID.
  - Exit codes: 0 OK, 1 upstream/network, 2 usage/validation, 3 not found or ambiguous place.
`)
}
