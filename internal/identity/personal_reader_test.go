package identity

import (
	"testing"

	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func TestPersonalReaderSelfSessionAndMembership(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	admin := f.adminLogin().Context
	project := ids.New()
	cmd := NewSelfPersonalReader(admin.PrincipalID)
	cmd.ProjectID, cmd.ExpectedProjectRevision = project, 1
	cmd.Key, cmd.Change = "personal.readers", "add_self"
	_, err := f.svc.CreateChallenge(ctx, admin, cmd)
	wantCode(t, err, errcode.Forbidden)

	// A system administrator must also belong to the project. Any project
	// role is sufficient for an administrator, but not for an ordinary user.
	f.grantRole(admin, project, f.admin, RoleViewer)
	wrong := *cmd
	wrong.actor = ids.New()
	_, err = f.svc.CreateChallenge(ctx, admin, &wrong)
	wantCode(t, err, errcode.Forbidden)
	browser := f.login("ada", adminPassword, f.adminSecret, ChannelBrowser).Context
	_, err = f.svc.CreateChallenge(ctx, browser, cmd)
	wantCode(t, err, errcode.Forbidden)
	ch, err := f.svc.CreateChallenge(ctx, admin, cmd)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := f.svc.VerifyChallenge(ctx, admin, ch.ChallengeID, f.fresh(f.adminSecret), "")
	if err != nil {
		t.Fatal(err)
	}
	key := f.idemKey()
	if _, err := f.svc.Execute(ctx, admin, grant.GrantID, key, cmd); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.Execute(ctx, browser, grant.GrantID, key, cmd)
	wantCode(t, err, errcode.Forbidden)
	f.mustSudo(admin, f.adminSecret, &SetProjectRole{ProjectID: project, PrincipalID: admin.PrincipalID, Role: RoleViewer, ExpectedRevision: 2, Grant: false})
	_, err = f.svc.Execute(ctx, admin, grant.GrantID, key, cmd)
	wantCode(t, err, errcode.Forbidden)
}

func TestPersonalReaderSelfOwnerLosesPolicyAccess(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	admin := f.adminLogin().Context
	member, setup := f.register(admin, authz.Human, "bob")
	secret := f.completeSetup(member.Name, setup, adminPassword)
	who := f.login(member.Name, adminPassword, secret, ChannelCLI).Context
	project := ids.New()
	f.grantRole(admin, project, member, RoleViewer)
	cmd := NewSelfPersonalReader(member.ID)
	cmd.ProjectID, cmd.ExpectedProjectRevision = project, 1
	cmd.Key, cmd.Change = "personal.readers", "add_self"
	_, err := f.svc.CreateChallenge(ctx, who, cmd)
	wantCode(t, err, errcode.Forbidden)

	f.grantRole(admin, project, member, RoleOwner)
	cmd.ExpectedProjectRevision = 2
	ch, err := f.svc.CreateChallenge(ctx, who, cmd)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := f.svc.VerifyChallenge(ctx, who, ch.ChallengeID, f.fresh(secret), "")
	if err != nil {
		t.Fatal(err)
	}
	f.mustSudo(admin, f.adminSecret, &SetProjectRole{ProjectID: project, PrincipalID: member.ID, Role: RoleOwner, ExpectedRevision: 2, Grant: false})
	_, err = f.svc.Execute(ctx, who, grant.GrantID, f.idemKey(), cmd)
	wantCode(t, err, errcode.Forbidden)
	if f.decision(who, ActPersonalRead, project).Allowed {
		t.Fatal("reader added after losing policy access")
	}
}
