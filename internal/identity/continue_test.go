package identity

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func TestOrdinaryAgentContinuation(t *testing.T) {
	f := newFixture(t)
	admin := f.adminLogin().Context
	p1, p2 := ids.New(), ids.New()
	agent, _ := f.register(admin, authz.Agent, "test@agent-a")
	f.grantRole(admin, p1, agent, RoleContributor)
	f.grantRole(admin, p2, agent, RoleContributor)
	token := f.issueToken(admin, agent, []Scope{ScopeRead, ScopeIngest}, p1, p2)
	old := f.exchange(token, SessionRequest{Scopes: []Scope{ScopeRead}, Projects: []ids.ID{p1}, TTL: time.Minute, Purpose: "synthetic task"})
	if old.Session.CredentialExpiresAt == nil || !old.Session.CredentialExpiresAt.After(old.Session.ExpiresAt) {
		t.Fatal("credential and session expiration not separately reported")
	}
	f.clk.Advance(2 * time.Minute)
	ctx := t.Context()
	got, err := f.svc.ContinueToken(ctx, token, old.Session.SessionID, 3600, "continue-one")
	if err != nil {
		t.Fatal(err)
	}
	if got.Token == "" || got.Replayed || got.Session.SessionID == old.Session.SessionID ||
		!slices.Equal(got.Session.Scopes, old.Session.Scopes) || !slices.Equal(got.Session.Projects, old.Session.Projects) ||
		got.Session.CredentialID != old.Session.CredentialID || got.Session.Purpose != old.Session.Purpose ||
		!got.Session.ExpiresAt.Equal(f.clk.Now().Add(time.Minute)) || !got.Session.CredentialExpiresAt.Equal(*old.Session.CredentialExpiresAt) {
		t.Fatal("continuation must preserve original authorization and tighter TTL")
	}
	ac, err := f.svc.AuthenticateToken(ctx, got.Token)
	if err != nil {
		t.Fatal(err)
	}
	if !f.decision(ac, ActCatalogRead, p1).Allowed || f.decision(ac, ActCatalogRead, p2).Allowed {
		t.Fatal("project isolation failed")
	}
	who, err := f.svc.WhoAmI(ctx, ac)
	if err != nil || who.Session.CredentialExpiresAt == nil || !who.Session.CredentialExpiresAt.Equal(*old.Session.CredentialExpiresAt) {
		t.Fatal("whoami expiration metadata missing", err)
	}
	replay, err := f.svc.ContinueToken(ctx, token, old.Session.SessionID, 3600, "continue-one")
	if err != nil || replay.Token != "" || !replay.Replayed || replay.OperationID != got.OperationID || replay.Session.SessionID != got.Session.SessionID {
		t.Fatal("same-key retry must return same receipt without secret", err)
	}
	if _, err := f.svc.ContinueToken(ctx, token, old.Session.SessionID, 30, "continue-one"); !isCode(err, errcode.IdempotencyConflict) {
		t.Fatal("changed request should conflict", err)
	}
	other, _ := f.register(admin, authz.Agent, "test@agent-b")
	otherToken := f.issueToken(admin, other, []Scope{ScopeRead}, p1)
	if _, err := f.svc.ContinueToken(ctx, otherToken, old.Session.SessionID, 60, "foreign"); !isCode(err, errcode.AuthRequired) {
		t.Fatal("unrelated credential must not continue", err)
	}
	f.mustSudo(admin, f.adminSecret, &RevokeSession{SessionID: old.Session.SessionID, Reason: "synthetic revocation"})
	if _, err := f.svc.ContinueToken(ctx, token, old.Session.SessionID, 3600, "continue-one"); !isCode(err, errcode.TokenRevoked) {
		t.Fatal("revocation of previous session must deny even replay after expiration", err)
	}
	f.mustSudo(admin, f.adminSecret, &RevokeCredential{CredentialID: old.Session.CredentialID, Reason: "synthetic revocation"})
	if _, err := f.svc.AuthenticateToken(ctx, got.Token); !isCode(err, errcode.TokenRevoked) && !isCode(err, errcode.TokenExpired) {
		t.Fatal("revoked credential must deny", err)
	}
}

func TestContinuationCannotUseHumanOrUnboundSession(t *testing.T) {
	f := newFixture(t)
	admin := f.adminLogin()
	agent, _ := f.register(admin.Context, authz.Agent, "test@agent-a")
	token := f.issueToken(admin.Context, agent, []Scope{ScopeRead})
	old := f.exchange(token, SessionRequest{})
	if _, err := f.svc.ContinueToken(t.Context(), token, old.Session.SessionID, 60, "unbound"); !isCode(err, errcode.Forbidden) {
		t.Fatal("unbound continuation must be denied", err)
	}
	if _, err := f.svc.ContinueToken(t.Context(), token, admin.Session.SessionID, 60, "human"); !isCode(err, errcode.AuthRequired) {
		t.Fatal("human session must not be continued with Agent credential", err)
	}
	if _, err := f.svc.ContinueToken(t.Context(), admin.Token, admin.Session.SessionID, 60, "human-token"); !isCode(err, errcode.AuthRequired) {
		t.Fatal("human session token must not be accepted as credential", err)
	}
}

func TestContinuationAtomicQuotaAndCredentialExpiry(t *testing.T) {
	f := newFixture(t)
	admin, agent, _ := limitedAgent(t, f, 1)
	project := ids.New()
	current := currentRev(t, f, agent.ID)
	res := f.mustSudo(admin, f.adminSecret, &IssueCredential{PrincipalID: agent.ID, ExpectedRevision: current, Scopes: []Scope{ScopeRead}, Projects: []ids.ID{project}, TTLSeconds: 120})
	old := f.exchange(res.Secret, SessionRequest{TTL: time.Minute})
	if _, err := f.svc.ContinueToken(t.Context(), res.Secret, old.Session.SessionID, 60, "over-quota"); !isCode(err, errcode.QuotaExceeded) {
		t.Fatal("live previous counts toward quota", err)
	}
	f.clk.Advance(90 * time.Second)
	const n = 8
	type result struct {
		out ContinuedSession
		err error
	}
	done := make(chan result, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			got, err := f.svc.ContinueToken(t.Context(), res.Secret, old.Session.SessionID, 60, "same-key")
			done <- result{got, err}
		})
	}
	wg.Wait()
	close(done)
	count := 0
	var id, op ids.ID
	for v := range done {
		if v.err != nil {
			t.Fatal(v.err)
		}
		if id == "" {
			id, op = v.out.Session.SessionID, v.out.OperationID
		}
		if v.out.Session.SessionID != id || v.out.OperationID != op || !v.out.Session.ExpiresAt.Equal(*old.Session.CredentialExpiresAt) {
			t.Fatal("concurrent continuation must bind same receipt and credential expiration")
		}
		if v.out.Token != "" {
			count++
		}
	}
	if count != 1 {
		t.Fatal("expected exactly one bearer issuance")
	}
	f.clk.Advance(31 * time.Second)
	if _, err := f.svc.ContinueToken(t.Context(), res.Secret, old.Session.SessionID, 60, "same-key"); !isCode(err, errcode.TokenExpired) {
		t.Fatal("expired credential cannot replay", err)
	}
}
