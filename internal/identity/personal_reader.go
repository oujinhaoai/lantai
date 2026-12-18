package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/oujinhaoai/lantai/internal/commands"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

// SelfPersonalReader exposes only a single-person delta through the existing
// project policy action. No request may provide a list or name another subject.
type SelfPersonalReader struct {
	ProjectID               ids.ID `json:"project_id"`
	Key                     string `json:"key"`
	Change                  string `json:"change"`
	ExpectedProjectRevision int64  `json:"expected_project_revision"`
	actor                   ids.ID
}

// NewSelfPersonalReader binds the subject to the authenticated principal.
// The actor is also checked against the verified human inside the transaction.
func NewSelfPersonalReader(actor ids.ID) *SelfPersonalReader {
	return &SelfPersonalReader{actor: actor}
}
func (c *SelfPersonalReader) action() authz.Action { return ActSetProjectPolicy }
func (c *SelfPersonalReader) project() ids.ID      { return c.ProjectID }
func (c *SelfPersonalReader) body() any            { return c }
func (c *SelfPersonalReader) targets() []Target {
	return []Target{
		{Kind: "project", ID: string(c.ProjectID), ExpectedRevision: c.ExpectedProjectRevision},
		{Kind: "principal", ID: string(c.actor)},
	}
}
func (c *SelfPersonalReader) check() error {
	if !c.actor.Valid() || !c.ProjectID.Valid() || c.ExpectedProjectRevision < 1 ||
		c.Key != "personal.readers" || (c.Change != "add_self" && c.Change != "remove_self") {
		return fmt.Errorf("expected a project, its positive access revision, personal.readers and add_self or remove_self")
	}
	return nil
}

// Replays require current membership, but must not reapply the original delta
// or compare its pre-write revision with the already updated project.
func (c *SelfPersonalReader) requireCaller(ctx context.Context, q commands.DBTX, v verified) error {
	if v.sess.Channel != ChannelCLI || c.actor != v.principal.ID {
		return errcode.New(errcode.Forbidden, "personal reader changes require your own CLI session")
	}
	roles, err := projectRolesOf(ctx, q, c.ProjectID, c.actor)
	if err != nil {
		return err
	}
	if len(roles) == 0 {
		return errcode.New(errcode.Forbidden, "project membership is required")
	}
	return nil
}

// Every role or project policy write advances the access revision returned by
// identity members. Check it both before showing the challenge and under the
// security guard in Execute. The policy row has its own revision for SetPolicy.
func (c *SelfPersonalReader) delta(ctx context.Context, q commands.DBTX) (*SetPolicy, error) {
	rev, err := projectRevision(ctx, q, c.ProjectID)
	if err != nil {
		return nil, err
	}
	if rev != c.ExpectedProjectRevision {
		return nil, preconditionFailed("project access revision changed; read members and review again")
	}
	values, err := resolvePolicies(ctx, q, c.ProjectID)
	if err != nil {
		return nil, err
	}
	pv := values[c.Key]
	var readers []ids.ID
	if (pv.Source != "project" && pv.Source != "default") || json.Unmarshal(pv.Value, &readers) != nil || readers == nil {
		return nil, preconditionFailed("cannot safely read project policy")
	}
	add := c.Change == "add_self"
	if slices.Contains(readers, c.actor) == add {
		return nil, preconditionFailed("personal reader membership already has the requested state")
	}
	if add {
		readers = append(readers, c.actor)
	} else {
		readers = slices.DeleteFunc(readers, func(id ids.ID) bool { return id == c.actor })
	}
	raw, err := json.Marshal(readers)
	if err != nil {
		return nil, err
	}
	update := &SetPolicy{ProjectID: c.ProjectID, Key: c.Key, Value: raw, ExpectedRevision: pv.Revision}
	if err := update.check(); err != nil {
		return nil, fixRequest("%v", err)
	}
	return update, nil
}

func (c *SelfPersonalReader) describe(ctx context.Context, q commands.DBTX) (string, error) {
	if _, err := c.delta(ctx, q); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s: %s, project %s, current account %s. Applies to ALL current and future personal assets in this project. Other readers and usage restrictions remain unchanged.", c.Key, c.Change, c.ProjectID, describePrincipal(ctx, q, c.actor)), nil
}
func (c *SelfPersonalReader) apply(ctx context.Context, e *applyEnv) (any, error) {
	update, err := c.delta(ctx, e.tx)
	if err != nil {
		return nil, err
	}
	if _, err = update.apply(ctx, e); err != nil {
		return nil, err
	}
	// Do not return other reader identities in the operation receipt or replay.
	return map[string]any{"project_id": c.ProjectID, "key": c.Key, "change": c.Change, "principal_id": c.actor, "project_revision": c.ExpectedProjectRevision + 1}, nil
}
