package chatgptauth

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// Product mark from https://caelis.dev/icon.svg, shared by the page and favicon.
//
//go:embed icon.svg
var productMark []byte

//go:embed callback.html
var callbackHTML string

func callbackServer(state, issuer string, complete func(callbackResult) error) *http.Server {
	return &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result := parseCallback(r, state, issuer)
		err := errUnexpectedCallback
		if r.URL.EscapedPath() == "/auth/callback" && !errors.Is(result.err, errUnexpectedCallback) {
			err = complete(result)
		}
		writeCallback(w, err)
	})}
}

// Only fixed strings enter the document, including on provider errors.
func writeCallback(w http.ResponseWriter, err error) {
	status, kind, title, message := http.StatusOK, "success", "Signed in to ChatGPT", "You can close this tab and return to Caelis in your terminal."
	switch {
	case errors.Is(err, ErrAuthorizationDenied), errors.Is(err, context.Canceled):
		status, kind, title, message = http.StatusBadRequest, "cancel", "Sign-in canceled", "Close this tab and return to your terminal to try again."
	case errors.Is(err, context.DeadlineExceeded):
		status, kind, title, message = http.StatusRequestTimeout, "failure", "Sign-in timed out", "Close this tab and start sign-in again from your terminal."
	case err != nil:
		status, kind, title, message = http.StatusBadRequest, "failure", "Sign-in failed", "Close this tab and return to Caelis in your terminal to try again."
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	w.WriteHeader(status)
	page := strings.NewReplacer("@mark", base64.StdEncoding.EncodeToString(productMark), "@kind", kind, "@title", title, "@message", message)
	_, _ = io.WriteString(w, page.Replace(callbackHTML))
}
