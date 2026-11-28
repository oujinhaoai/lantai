package identity

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/oujinhaoai/lantai/internal/commands"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/event"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

// ContinuedSession deliberately retains only session metadata in the durable
// receipt. A replay never retrieves or issues another bearer secret.
type ContinuedSession struct {
	Token       string      `json:"token,omitempty"`
	Session     SessionInfo `json:"session"`
	OperationID ids.ID      `json:"operation_id"`
	Replayed    bool        `json:"replayed"`
}

// ContinueToken is an explicit ordinary Agent exchange, not a refresh of a
// human grant or delegated session. The caller supplies the still-valid
// credential and the immutable prior session ID, with no scope overrides.
func (s *Service) ContinueToken(ctx context.Context, token string, previous ids.ID, seconds int64, key string) (ContinuedSession, error) {
	var out ContinuedSession
	if !previous.Valid() || seconds < 1 || seconds > 3600 {
		return out, fixRequest("previous_session_id and ttl_seconds (1-3600) are required")
	}
	if !wellFormedToken(token, CredentialPrefix) {
		return out, invalidCredentials()
	}
	ctx, release, err := s.write(ctx, false)
	if err != nil {
		return out, err
	}
	defer release()
	c, err := scanCredential(s.main.QueryRowContext(ctx, `SELECT `+credentialCols+` FROM identity_credentials WHERE secret_hash = ?`, tokenHash(token)))
	if errors.Is(err, errNotFound) {
		return out, invalidCredentials()
	}
	if err != nil {
		return out, err
	}
	if !c.RevokedAt.IsZero() {
		return out, sessionErr(errcode.TokenRevoked)
	}
	if !s.now().Before(c.ExpiresAt) {
		return out, sessionErr(errcode.TokenExpired)
	}
	p, err := loadPrincipal(ctx, s.main, c.PrincipalID)
	if err != nil {
		return out, err
	}
	if p.Kind != authz.Agent || p.State != StateActive {
		return out, sessionErr(errcode.TokenRevoked)
	}
	epoch, err := s.recoveryEpoch(ctx)
	if err != nil {
		return out, err
	}
	old, err := loadSession(ctx, s.runtime, previous)
	if errors.Is(err, errNotFound) {
		return out, invalidCredentials()
	}
	if err != nil {
		return out, err
	}
	// Check the binding before exposing any details, even to another Agent.
	if old.PrincipalID != p.ID || old.CredentialID != c.ID {
		return out, invalidCredentials()
	}
	// Unlike ordinary authentication, natural expiration is allowed here:
	// possession of the original live credential is mandatory. Explicit
	// revocation, session end, epoch changes and delegation never qualify.
	if old.PrincipalKind != authz.Agent || old.Kind != sessionNormal || old.Channel != ChannelCLI ||
		old.ParentID != "" || old.DelegatedBy != "" || len(old.Actions) != 0 ||
		!old.EndedAt.IsZero() || old.AuthEpoch != p.AuthEpoch || old.RecoveryEpoch != epoch {
		return out, sessionErr(errcode.TokenRevoked)
	}
	var revoked int
	if err := s.main.QueryRowContext(ctx, `SELECT count(*) FROM identity_session_revocations WHERE session_id = ?`, old.ID).Scan(&revoked); err != nil {
		return out, err
	}
	if revoked != 0 {
		return out, sessionErr(errcode.TokenRevoked)
	}
	// Require an explicitly project-bound prior session; do not introduce a
	// new grant or infer an unrestricted project/scope set.
	allowed := intersect(c.Scopes, kindScopes[p.Kind])
	if len(old.Projects) == 0 || len(old.Scopes) == 0 || len(allowed) == 0 ||
		!subset(old.Projects, c.Projects) || !subset(old.Scopes, allowed) {
		return out, errcode.New(errcode.Forbidden, "continuation requires the original explicit project and scope bounds")
	}
	const commandType = "identity.session_continue"
	hash, err := commands.RequestHash(commands.HashInput{CommandType: commandType,
		Targets: []string{string(old.ID), string(c.ID)}, Body: []byte(jsonText(map[string]int64{"ttl_seconds": seconds}))})
	if err != nil {
		return out, err
	}
	op, err := s.newID()
	if err != nil {
		return out, err
	}
	rev, err := policyRevision(ctx, s.main)
	if err != nil {
		return out, err
	}
	cmd := commands.Context{OperationID: op, ActorID: p.ID, IdempotencyKey: key, RequestHash: hash,
		CommandType: commandType, PolicyRevision: rev, RecoveryEpoch: epoch}
	if err := cmd.Validate(); err != nil {
		return out, fixRequest("%v", err)
	}
	var issuedToken string
	resp, err := s.rtStore.Execute(ctx, s.runtime, cmd, func(ctx context.Context, tx *sql.Tx) (commands.Result, error) {
		var result commands.Result
		if err := s.checkSessionQuotaIfLimited(ctx, tx, p); err != nil {
			return result, err
		}
		max := old.ExpiresAt.Sub(old.CreatedAt)
		if max <= 0 {
			return result, sessionErr(errcode.TokenRevoked)
		}
		exp, err := s.ttl(time.Duration(seconds)*time.Second, max, c.ExpiresAt)
		if err != nil {
			return result, err
		}
		id, err := s.newID()
		if err != nil {
			return result, err
		}
		tok, digest, err := newToken(SessionPrefix)
		if err != nil {
			return result, err
		}
		r := sessionRow{ID: id, TokenHash: digest, PrincipalID: p.ID, PrincipalKind: p.Kind,
			Kind: sessionNormal, Channel: ChannelCLI, CredentialID: c.ID, Purpose: old.Purpose, Model: old.Model,
			Scopes: old.Scopes, Projects: old.Projects, AuthEpoch: p.AuthEpoch, RecoveryEpoch: epoch,
			CreatedAt: s.now(), ExpiresAt: exp}
		ev, err := s.event(evParams{typ: EvSessionStarted, aggType: "session", aggID: id, revision: 1,
			actor: p.ID, session: id, operation: op, payload: r.info()})
		if err != nil {
			return result, err
		}
		if err = insertSession(ctx, tx, r); err != nil {
			return result, err
		}
		issuedToken = tok
		return commands.Result{Status: commands.ReceiptSucceeded, ResponseCode: 201,
			ResultRefs: []commands.ResultRef{{Kind: "session", ID: id}}, Events: []event.Envelope{ev}}, nil
	})
	if err != nil {
		return out, err
	}
	if resp.Receipt == nil || len(resp.Receipt.ResultRefs) != 1 {
		return out, errors.New("identity: continuation receipt has no session")
	}
	v, err := s.verify(ctx, resp.Receipt.ResultRefs[0].ID)
	if err != nil {
		return out, err
	}
	if v.problem != "" {
		return out, sessionErr(v.problem)
	}
	if v.sess.PrincipalID != p.ID || v.sess.CredentialID != c.ID {
		return out, invalidCredentials()
	}
	info := v.sess.info()
	info.CredentialExpiresAt = v.credentialExpiresAt
	return ContinuedSession{Token: issuedToken, Session: info, OperationID: resp.Receipt.OperationID,
		Replayed: resp.Outcome == commands.OutcomeReplay}, nil
}

func (s *Service) checkSessionQuotaIfLimited(ctx context.Context, tx *sql.Tx, p Principal) error {
	if check := s.sessionQuota(p); check != nil {
		return check(ctx, tx)
	}
	return nil
}
