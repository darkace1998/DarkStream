package commands

import (
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/darkace1998/video-converter-common/utils"
)

// #nosec G101 - this is the name of an environment variable, not a credential
const masterAPIKeyEnvVar = "DARKSTREAM_API_KEY"

// errCommandFailed signals that a command should exit non-zero. The failure
// has already been reported to the user via slog, so callers only need to
// translate it into a process exit code.
var errCommandFailed = errors.New("command failed")

// Job status constants shared across command output.
const (
	statusPending    = "pending"
	statusProcessing = "processing"
	statusCompleted  = "completed"
	statusFailed     = "failed"
	statusCancelled  = "cancelled"
)

// Query parameter names used when building master API request URLs.
const (
	paramJobID = "job_id"
	paramLimit = "limit"
)

// Table column headers shared across command output.
const (
	colStatus = "Status"
	colSource = "Source"
)

// truncate shortens s to at most limit characters for table output, keeping
// the start of the text, or its end if keepEnd is set (the file name of a path).
func truncate(s string, limit int, keepEnd bool) string {
	const ellipsis = "..."
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	keep := limit - len(ellipsis)
	if keepEnd {
		return ellipsis + string(runes[len(runes)-keep:])
	}
	return string(runes[:keep]) + ellipsis
}

var masterHTTPClient = &http.Client{Timeout: 15 * time.Second}

func newMasterRequest(method, requestURL string, body io.Reader, contentType string) (*http.Request, error) {
	req, err := http.NewRequest(method, requestURL, body)
	if err != nil {
		return nil, err
	}

	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	if apiKey := os.Getenv(masterAPIKeyEnvVar); apiKey != "" {
		if err := utils.ValidateSecureTransport(requestURL, true); err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	return req, nil
}

func doMasterRequest(req *http.Request) (*http.Response, error) {
	return masterHTTPClient.Do(req)
}
