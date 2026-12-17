package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

const (
	ExitOK       = 0
	ExitUpstream = 1
	ExitUsage    = 2
	ExitNotFound = 3
)

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code       string         `json:"code"`
	Message    string         `json:"message"`
	StatusCode int            `json:"status_code,omitempty"`
	RetryAfter string         `json:"retry_after,omitempty"`
	Candidates []portus.Place `json:"candidates,omitempty"`
}

func writeError(w io.Writer, human bool, err error) int {
	code := ExitUpstream
	body := errorBody{
		Code:    "upstream_error",
		Message: err.Error(),
	}

	var valErr *portus.ValidationError
	var nfErr *portus.NotFoundError
	var ambErr *portus.AmbiguousPlaceError
	var upErr *portus.UpstreamError

	switch {
	case errors.As(err, &valErr):
		code = ExitUsage
		body.Code = "invalid_input"
		body.Message = valErr.Message
	case errors.As(err, &ambErr):
		code = ExitNotFound
		body.Code = "ambiguous_place"
		body.Message = ambErr.Error()
		body.Candidates = ambErr.Candidates
	case errors.As(err, &nfErr):
		code = ExitNotFound
		body.Code = "not_found"
		body.Message = nfErr.Message
	case errors.As(err, &upErr):
		code = ExitUpstream
		if upErr.Blocked {
			body.Code = "rate_limited"
		} else {
			body.Code = "upstream_error"
		}
		body.Message = upErr.Error()
		body.StatusCode = upErr.StatusCode
		body.RetryAfter = upErr.RetryAfter
	}

	if human {
		_, _ = fmt.Fprintf(w, "Error: %s\n", sanitizeText(body.Message))
		if len(body.Candidates) > 0 {
			_, _ = fmt.Fprintln(w, "Matches (re-run with --type puerto|localidad|playa or the numeric ID):")
			for _, c := range body.Candidates {
				_, _ = fmt.Fprintf(w, "  %-6d  %-8s  %s\n", c.ID, sanitizeText(string(c.Type)), sanitizeText(c.Name))
			}
		}
		return code
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(errorEnvelope{Error: body})
	return code
}
