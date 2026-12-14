// Package claudeproxy keeps the Anthropic credential out of sandboxes.
//
// Each job gets its own token for the proxy. The sandbox gets that token in
// place of the real credential, and ANTHROPIC_BASE_URL pointing at the
// proxy. The proxy swaps the job's token for the real credential and
// forwards the request to Anthropic.
//
// The token's hash is stored with its job, so every replica of the service
// accepts it, and a restart does not lose it. It works only while its job's
// lease is live, so a leaked token is useless once the job ends or its
// worker dies.
package claudeproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"

	"github.com/ansg191/claude-copilot/internal/logging"
)

// Job tokens start like real credentials, in case Claude Code checks the
// format.
const (
	apiKeyPrefix = "sk-ant-api03-"
	oauthPrefix  = "sk-ant-oat01-"
)

// allowedPaths are the only paths forwarded: the Messages API, which is all
// Claude Code needs to run.
var allowedPaths = []string{"/v1/messages", "/v1/messages/count_tokens"}

// maxLoggedBody caps how much of an error response is logged.
const maxLoggedBody = 4096

// TokenStore keeps each job's token hash. *postgres.Store satisfies it.
type TokenStore interface {
	// SetClaudeToken stores sha256 with the job, which must be running.
	SetClaudeToken(ctx context.Context, jobID int64, sha256 []byte) error
	// FindClaudeTokenJob returns the job with sha256, if its lease is live.
	FindClaudeTokenJob(ctx context.Context, sha256 []byte) (jobID int64, found bool, err error)
}

// Proxy forwards Claude Code's API requests to Anthropic. It uses the API
// key if one is set, and the OAuth token otherwise.
type Proxy struct {
	apiKey     string
	oauthToken string
	store      TokenStore
	forward    *httputil.ReverseProxy
}

// NewProxy returns a Proxy that keeps tokens in store and forwards to
// upstream, normally https://api.anthropic.com.
func NewProxy(upstream *url.URL, apiKey, oauthToken string, store TokenStore) *Proxy {
	p := &Proxy{apiKey: apiKey, oauthToken: oauthToken, store: store}
	p.forward = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstream)
			p.setCredential(r.Out.Header)
			// Go's transport then asks for gzip itself and unzips the
			// response, so error bodies can be logged as text.
			r.Out.Header.Del("Accept-Encoding")
		},
		// Pass streamed events through as they arrive.
		FlushInterval:  -1,
		ModifyResponse: logResponse,
		ErrorHandler:   handleForwardError,
	}

	return p
}

// CreateToken returns a new token for the job jobID, which must be running.
// The token works until the job's lease ends.
func (p *Proxy) CreateToken(ctx context.Context, jobID int64) (string, error) {
	prefix := oauthPrefix
	if p.apiKey != "" {
		prefix = apiKeyPrefix
	}

	token := prefix + rand.Text()
	if err := p.store.SetClaudeToken(ctx, jobID, hashToken(token)); err != nil {
		return "", err
	}

	return token, nil
}

// CredentialEnv returns the env var that Claude Code should read a job
// token from: the one for the kind of credential the proxy swaps in.
func (p *Proxy) CredentialEnv() string {
	if p.apiKey != "" {
		return "ANTHROPIC_API_KEY"
	}

	return "CLAUDE_CODE_OAUTH_TOKEN"
}

// ServeHTTP checks the request's job token and path, then forwards it.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	jobID, found, err := p.store.FindClaudeTokenJob(r.Context(), hashToken(readToken(r.Header)))
	if err != nil {
		slog.Error("claudeproxy: find token", "err", err)
		writeError(w, http.StatusInternalServerError, "api_error", "claudeproxy: cannot check token")

		return
	}

	if !found {
		slog.Warn("claudeproxy: unknown token", "method", r.Method, "path", r.URL.Path, "remote_addr", r.RemoteAddr)
		writeError(w, http.StatusUnauthorized, "authentication_error", "claudeproxy: unknown token, or its job has ended")

		return
	}

	log := slog.With("job", jobID)
	if !slices.Contains(allowedPaths, r.URL.Path) {
		log.Warn("claudeproxy: path not allowed", "method", r.Method, "path", r.URL.Path)
		writeError(w, http.StatusForbidden, "permission_error", "claudeproxy: path not allowed")

		return
	}

	log.Debug("claudeproxy: forwarding", "method", r.Method, "path", r.URL.Path,
		"anthropic_beta", r.Header.Get("anthropic-beta"))
	p.forward.ServeHTTP(w, r.WithContext(logging.Put(r.Context(), log)))
}

// hashToken returns the SHA-256 of token, which is what the store keeps.
// Tokens are random, so a plain hash is enough.
func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// setCredential replaces the job token in h with the real credential.
func (p *Proxy) setCredential(h http.Header) {
	h.Del("x-api-key")
	h.Del("Authorization")

	if p.apiKey != "" {
		h.Set("x-api-key", p.apiKey)
		return
	}

	h.Set("Authorization", "Bearer "+p.oauthToken)
}

// readToken returns the token Claude Code sent: in x-api-key for an API
// key, or as a Bearer token for an OAuth token.
func readToken(h http.Header) string {
	if key := h.Get("x-api-key"); key != "" {
		return key
	}

	token, _ := strings.CutPrefix(h.Get("Authorization"), "Bearer ")

	return token
}

// logResponse logs Anthropic's response to a request. For an error, it also
// logs the start of the body, then puts the body back for Claude Code.
func logResponse(resp *http.Response) error {
	log := logging.Get(resp.Request.Context())

	path := resp.Request.URL.Path
	if resp.StatusCode < 400 {
		log.Debug("claudeproxy: response", "path", path, "status", resp.StatusCode)
		return nil
	}

	start, err := io.ReadAll(io.LimitReader(resp.Body, maxLoggedBody))
	if err != nil {
		return err
	}

	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(start), resp.Body), resp.Body}
	log.Warn("claudeproxy: error response", "path", path, "status", resp.StatusCode, "body", string(start))

	return nil
}

// handleForwardError answers a request that could not reach Anthropic.
func handleForwardError(w http.ResponseWriter, r *http.Request, err error) {
	logging.Get(r.Context()).Warn("claudeproxy: forward", "path", r.URL.Path, "err", err)
	writeError(w, http.StatusBadGateway, "api_error", "claudeproxy: cannot reach Anthropic")
}

// writeError writes an error in the Anthropic API's format, so Claude Code
// shows it like any other API error.
func writeError(w http.ResponseWriter, status int, errType, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errType, "message": msg},
	})
}
