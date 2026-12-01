package client

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// APIError is a non-2xx answer from Arc.
type APIError struct {
	Method     string
	Path       string
	Status     int
	Message    string // Arc's "error" text
	Detail     string // Arc's "message" text, when it sent both
	Code       string // Arc's machine-readable "code", when present
	Body       string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	msg := e.Message
	if e.Detail != "" {
		msg += " (" + e.Detail + ")"
	}
	return fmt.Sprintf("Arc answered %d to %s %s: %s", e.Status, e.Method, e.Path, msg)
}

// RouteMissing reports a 404 from Arc's router itself: the route is not
// registered, so the feature is off in this node's configuration (or the
// server predates it). It never means a resource is gone.
func (e *APIError) RouteMissing() bool {
	return e.Status == http.StatusNotFound && strings.HasPrefix(e.Message, "Cannot ")
}

// AmbiguousError is a mutating request whose outcome is unknown: it was sent,
// and either no answer came back or Arc answered with an error that can
// follow a write that committed (a forwarded apply whose acknowledgement was
// lost, a leadership change after the entry was queued). The resource
// resolves it (by name, or by rotating a token); it must not be retried
// blindly when the resource has no unique key.
type AmbiguousError struct {
	Method string
	Path   string
	Err    error
	API    *APIError // the answer, when there was one
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("%s %s: outcome unknown, the request may or may not have taken effect: %v", e.Method, e.Path, e.Err)
}

func (e *AmbiguousError) Unwrap() error { return e.Err }

// TransportError is a failure to talk to Arc. For a read, or a mutating
// request that never left this process (NotSent), nothing happened on the
// server.
type TransportError struct {
	Method  string
	Path    string
	Err     error
	NotSent bool
}

func (e *TransportError) Error() string {
	return fmt.Sprintf("%s %s: %v", e.Method, e.Path, e.Err)
}

func (e *TransportError) Unwrap() error { return e.Err }

// preCommitPhrases are the refusals Arc sends before anything is written:
// a policy kind being adopted, a node that has not caught up, a forward that
// could not reach its target, a database delete that did not start. Matched
// on the text because Arc does not send a code for most of them; each comes
// from a fixed string in Arc's source.
var preCommitPhrases = []string{
	"being adopted",
	"not caught up",
	"has not caught up",
	"could not be reached",
	"nothing was written",
	"nothing was created",
	"nothing was deleted",
	"database deletion rejected:",
	"database deletion not run:",
	"a tier scan is running",
	"a tier migration cycle is running",
	"re-home",
}

// preCommitCodes are Arc's machine-readable codes for refusals that committed
// nothing and clear by themselves.
var preCommitCodes = map[string]bool{
	"not_caught_up":   true,
	"node_id_unknown": true,
	"token_changed":   true,
}

// IsPreCommitRefusal reports an answer that refused the request before
// anything was written, and that clears on its own.
func IsPreCommitRefusal(e *APIError) bool {
	if e == nil {
		return false
	}
	if preCommitCodes[e.Code] {
		return true
	}
	switch e.Status {
	case http.StatusTooManyRequests:
		return true
	case http.StatusServiceUnavailable, http.StatusConflict:
		lower := strings.ToLower(e.Message + " " + e.Detail)
		// Sent to the wrong node: it does not clear by waiting.
		if strings.Contains(lower, "not primary writer") {
			return false
		}
		for _, p := range preCommitPhrases {
			if strings.Contains(lower, p) {
				return true
			}
		}
	}
	return false
}

// ambiguousStatus reports a status that, on a mutating request, does not
// rule out that the write committed: any 5xx that is not a known pre-commit
// refusal.
func (e *APIError) ambiguousStatus() bool {
	return e.Status >= 500 && !IsPreCommitRefusal(e) && !e.WrongNode() && !e.nameTaken()
}

// nameTaken reports an answer that says the name is already in use. Arc
// 26.09 sends it as a 500 for tokens; whatever the status, it is a definite
// answer, never an unknown outcome. Treating it as unknown would make the
// provider adopt (and rotate) somebody else's token.
func (e *APIError) nameTaken() bool {
	return strings.Contains(strings.ToLower(e.Message), "already exists")
}

// WrongNode reports a refusal because the request reached a node that may
// not perform it (Arc: "... is not primary writer; route to the primary
// writer"). Nothing was done, and waiting does not help.
func (e *APIError) WrongNode() bool {
	return e.Status == http.StatusServiceUnavailable && strings.Contains(strings.ToLower(e.Message), "not primary writer")
}

// retryable reports an error worth sending the same request again for.
func retryable(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		var amb *AmbiguousError
		if errors.As(err, &amb) {
			return false
		}
		return IsPreCommitRefusal(ae)
	}
	var te *TransportError
	if errors.As(err, &te) {
		// A read, or a write that never left: nothing happened.
		return true
	}
	return false
}

// IsNotFound reports a 404 that names a missing resource, not a missing
// route. Callers still pass the body check of the resource they expect
// (NotFoundIs) where Arc uses 404 for something else.
func IsNotFound(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	var amb *AmbiguousError
	if errors.As(err, &amb) {
		return false
	}
	return ae.Status == http.StatusNotFound && !ae.RouteMissing()
}

// NotFoundIs reports a 404 whose message contains one of the given phrases.
func NotFoundIs(err error, phrases ...string) bool {
	if !IsNotFound(err) {
		return false
	}
	var ae *APIError
	errors.As(err, &ae)
	lower := strings.ToLower(ae.Message)
	for _, p := range phrases {
		if strings.Contains(lower, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

// IsAlreadyExists reports Arc's "already exists" answers: 409 for most
// resources, 400 for retention policies, continuous queries and team
// memberships, and 500 for a duplicate token on Arc 26.09.
func IsAlreadyExists(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	lower := strings.ToLower(ae.Message)
	switch ae.Status {
	case http.StatusConflict:
		return strings.Contains(lower, "already") || strings.Contains(lower, "exists") || strings.Contains(lower, "duplicate") || strings.Contains(lower, "unique")
	case http.StatusBadRequest, http.StatusInternalServerError:
		return strings.Contains(lower, "already exists") || strings.Contains(lower, "already a member") || strings.Contains(lower, "unique constraint")
	}
	return false
}

// IsAmbiguous reports an outcome-unknown error.
func IsAmbiguous(err error) bool {
	var amb *AmbiguousError
	return errors.As(err, &amb)
}

// IsRouteMissing reports a route Arc does not serve.
func IsRouteMissing(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.RouteMissing()
}

// StatusOf returns the HTTP status of an APIError in err, or 0.
func StatusOf(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// FeatureError explains a route-missing answer for a feature.
func FeatureError(err error, feature, configKey string) error {
	if !IsRouteMissing(err) {
		return err
	}
	return fmt.Errorf("%s is not available on this Arc: the API route is not registered. Enable it with %s (and restart Arc), or check that the server is recent enough. Arc said: %w", feature, configKey, err)
}
