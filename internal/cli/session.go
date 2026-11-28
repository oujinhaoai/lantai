package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

type sessionMetadata struct {
	SessionID           ids.ID     `json:"session_id"`
	PrincipalID         ids.ID     `json:"principal_id"`
	PrincipalKind       string     `json:"principal_kind"`
	Kind                string     `json:"session_kind"`
	Channel             string     `json:"channel"`
	CredentialID        ids.ID     `json:"credential_id,omitempty"`
	Projects            []ids.ID   `json:"projects,omitempty"`
	Scopes              []string   `json:"scopes"`
	CreatedAt           time.Time  `json:"created_at"`
	ExpiresAt           time.Time  `json:"expires_at"`
	CredentialExpiresAt *time.Time `json:"credential_expires_at,omitempty"`
}

type sessionContinuation struct {
	Previous  ids.ID `json:"previous_session_id"`
	Key       string `json:"idempotency_key"`
	Seconds   int    `json:"ttl_seconds"`
	Completed bool   `json:"completed"`
}

type statusInfo struct {
	Status               string               `json:"status"`
	Source               string               `json:"source"`
	Session              *sessionMetadata     `json:"session,omitempty"`
	Continuation         *sessionContinuation `json:"continuation,omitempty"`
	SessionExpiryHint    string               `json:"session_expiry_hint,omitempty"`
	CredentialExpiryHint string               `json:"credential_expiry_hint,omitempty"`
	Next                 string               `json:"next"`
}

func loadSelectedSession(c *client.Client, path string) (sessionFile, error) {
	var saved sessionFile
	if err := client.LoadState(path, &saved); err != nil {
		return saved, err
	}
	if saved.Schema != "lantai.client-session/v1" || saved.Origin != c.Origin() {
		return sessionFile{}, usage("session file belongs to a different server")
	}
	return saved, nil
}

func readSessionMetadata(ctx context.Context, c *client.Client, token string) (*sessionMetadata, error) {
	if err := c.SetSessionToken(token); err != nil {
		return nil, err
	}
	r, err := c.Do(ctx, http.MethodGet, "/api/v1/whoami", nil, client.Options{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Session *sessionMetadata `json:"session"`
	}
	if err = r.Decode(&out); err != nil {
		return nil, err
	}
	if out.Session == nil || !out.Session.SessionID.Valid() {
		return nil, errors.New("client: server did not return session metadata")
	}
	return out.Session, nil
}

func expiryHint(now, expires time.Time) string {
	if expires.IsZero() {
		return "unknown"
	}
	if !now.Before(expires) {
		return "elapsed"
	}
	if expires.Sub(now) <= 10*time.Minute {
		return "expiring"
	}
	return "remaining"
}

func sessionStatus(ctx context.Context, c *client.Client, o options) (client.Response, error) {
	var saved sessionFile
	if o.session == "" {
		return client.Response{}, usage("session status requires --session-file")
	}
	var err error
	saved, err = loadSelectedSession(c, o.session)
	if err != nil {
		return client.Response{}, err
	}
	out := statusInfo{Session: saved.Metadata, Continuation: saved.Continuation, Source: "local_cached", Status: "missing",
		Next: "Use only an explicitly authorized credential for session exchange; human actions still require human approval."}
	if saved.Token != "" {
		m, e := readSessionMetadata(ctx, c, saved.Token)
		if e == nil {
			out.Session, out.Status, out.Source = m, "active", "server_verified"
			out.Next = "Continue ordinary work; if needed use a short continuation with the original explicit Agent credential and project bounds."
		} else {
			out.Status = "unknown"
			var apiErr *client.APIError
			if errors.As(e, &apiErr) && !apiErr.Protocol {
				switch apiErr.Body.Code {
				case errcode.TokenExpired:
					out.Status, out.Source = "expired", "server_rejected"
				case errcode.TokenRevoked:
					out.Status, out.Source = "revoked", "server_rejected"
				case errcode.AuthRequired:
					out.Status, out.Source = "rejected", "server_rejected"
				}
			}
			out.Next = "Do not infer permission from cached metadata; check the server and obtain authorized help if needed."
		}
	}
	if out.Session != nil {
		now := time.Now()
		out.SessionExpiryHint = expiryHint(now, out.Session.ExpiresAt)
		if out.Session.CredentialExpiresAt != nil {
			out.CredentialExpiryHint = expiryHint(now, *out.Session.CredentialExpiresAt)
		}
	}
	if saved.Continuation != nil && !saved.Continuation.Completed {
		out.Next = "Continuation pending: reconcile with the original previous_session_id, ttl_seconds and key; do not blindly issue a new session."
	}
	body, err := json.Marshal(out)
	return client.Response{Status: 200, Body: body}, err
}

var continuationKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func continueSession(ctx context.Context, c *client.Client, o options) (client.Response, error) {
	previous := ids.ID(o.id)
	if o.session == "" || o.tokenFile == "" || !previous.Valid() || !continuationKeyRE.MatchString(o.key) ||
		o.ttlSeconds < 1 || o.ttlSeconds > 3600 || o.input != "" {
		return client.Response{}, usage("continue requires --session-file, --token-file, --id PREVIOUS_SESSION, --ttl-seconds 1-3600 and original --idempotency-key; no scope override")
	}
	if sameAssetFile(o.session, o.tokenFile) || sameAssetFile(o.session+".lock", o.tokenFile) {
		return client.Response{}, usage("credential and session state must be separate private files")
	}
	unlock, err := client.LockSessionState(o.session)
	if err != nil {
		return client.Response{}, err
	}
	defer unlock()
	saved, err := loadSelectedSession(c, o.session)
	if err != nil {
		return client.Response{}, err
	}
	if saved.Token == "" {
		return client.Response{}, usage("a previous session file is required")
	}
	req := sessionContinuation{Previous: previous, Key: o.key, Seconds: o.ttlSeconds}
	if prior := saved.Continuation; prior != nil && !prior.Completed && (prior.Previous != req.Previous || prior.Key != req.Key || prior.Seconds != req.Seconds) {
		return client.Response{}, usage("an unresolved continuation exists; reuse its original session ID, key and TTL")
	}
	alreadySaved := saved.Continuation != nil && saved.Continuation.Completed && saved.Continuation.Previous == previous &&
		saved.Continuation.Key == req.Key && saved.Continuation.Seconds == req.Seconds
	if saved.Metadata == nil {
		saved.Metadata, err = readSessionMetadata(ctx, c, saved.Token)
		if err != nil {
			return client.Response{}, usage("legacy session metadata unavailable; use explicitly authorized exchange rather than guessing")
		}
	}
	if !alreadySaved && (saved.Metadata.SessionID != previous || saved.Metadata.PrincipalKind != "agent" || saved.Metadata.Kind != "normal" ||
		saved.Metadata.Channel != "cli" || !saved.Metadata.CredentialID.Valid() || len(saved.Metadata.Projects) == 0) {
		return client.Response{}, usage("continuation requires the original explicitly project-bound ordinary Agent CLI session")
	}
	b, err := client.ReadPrivate(o.tokenFile)
	if err != nil {
		return client.Response{}, err
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return client.Response{}, usage("explicit credential file is empty")
	}
	if !alreadySaved {
		saved.Continuation = &req
		if err := client.SaveState(o.session, saved); err != nil {
			return client.Response{}, err
		}
	}
	// Use a fresh client: legacy metadata lookup may have set a bearer token.
	// The continuation endpoint accepts only the explicit long-lived credential.
	unauthed, err := client.New(client.Config{BaseURL: o.server, AllowHTTP: o.allowHTTP, CAFile: o.caFile})
	if err != nil {
		return client.Response{}, err
	}
	defer unauthed.Close()
	r, err := unauthed.Do(ctx, http.MethodPost, "/api/v1/sessions/continue",
		map[string]any{"token": token, "previous_session_id": previous, "ttl_seconds": o.ttlSeconds}, client.Options{IdempotencyKey: o.key})
	if err != nil {
		return r, err
	}
	var out struct {
		Token       string           `json:"token"`
		Session     *sessionMetadata `json:"session"`
		OperationID ids.ID           `json:"operation_id"`
		Replayed    bool             `json:"replayed"`
	}
	if err = r.Decode(&out); err != nil {
		return r, err
	}
	if out.Session == nil || !out.Session.SessionID.Valid() || !out.OperationID.Valid() ||
		out.Session.PrincipalID != saved.Metadata.PrincipalID || out.Session.CredentialID != saved.Metadata.CredentialID {
		return client.Response{}, errors.New("client: invalid continuation response")
	}
	localStatus := "needs_reconciliation"
	if !out.Replayed && out.Token != "" && !alreadySaved {
		m, err := readSessionMetadata(ctx, c, out.Token)
		if err != nil {
			return client.Response{}, err
		}
		if m.SessionID != out.Session.SessionID {
			return client.Response{}, errors.New("client: continuation session mismatch")
		}
		req.Completed = true
		saved.Token, saved.Metadata, saved.Continuation = out.Token, m, &req
		if err := client.SaveState(o.session, saved); err != nil {
			return client.Response{}, err
		}
		localStatus = "saved"
	} else if out.Replayed && out.Token == "" && alreadySaved && saved.Metadata.SessionID == out.Session.SessionID {
		m, err := readSessionMetadata(ctx, c, saved.Token)
		if err == nil && m.SessionID == out.Session.SessionID {
			localStatus = "saved"
		}
	}
	// Never print either credential or session token. A lost first response
	// cannot be recovered by replaying its secret; preserve the original file.
	body, err := json.Marshal(map[string]any{"session": out.Session, "operation_id": out.OperationID,
		"replayed": out.Replayed, "local_status": localStatus})
	return client.Response{Status: r.Status, Body: body}, err
}
