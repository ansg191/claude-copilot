// Package webhook serves GitLab's deliveries: the system hook, which tells
// claude-copilot where the bot was added or removed, and the project
// webhooks, which tell it what people ask the bot.
package webhook

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
)

// maxBodyBytes caps the webhook body size.
const maxBodyBytes = 10 << 20

// readBody reads r's body, at most maxBodyBytes of it. If it cannot, it
// writes the error response and returns false.
func readBody(w http.ResponseWriter, r *http.Request, log *slog.Logger) ([]byte, bool) {
	// Swap in the size-limited body; the server closes r.Body for us.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	body, err := io.ReadAll(r.Body)
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		log.Warn("webhook: rejected: body too large", "max_bytes", maxBodyBytes)
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)

		return nil, false
	}

	if err != nil {
		log.Warn("webhook: rejected: read body", "err", err)
		http.Error(w, "read body", http.StatusBadRequest)

		return nil, false
	}

	return body, true
}
