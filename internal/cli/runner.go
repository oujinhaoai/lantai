package cli

import (
	"context"
	"encoding/json"

	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/canonjson"
)

func textRunnerCommand(ctx context.Context, c *client.Client, action string, o options) (client.Response, error) {
	if action == "comfy" {
		if o.input == "" || o.state == "" || o.directory == "" {
			return client.Response{}, usage("runner comfy requires --input, --directory and --state")
		}
		raw, err := readInputBytes(o.input)
		if err != nil {
			return client.Response{}, err
		}
		var plan client.ComfyProductionPlan
		if _, err = canonjson.Canonicalize(raw); err != nil {
			return client.Response{}, usage("one canonicalizable JSON plan required")
		}
		if err = strictDecode(raw, &plan); err != nil {
			return client.Response{}, err
		}
		result, err := c.RunComfyProduction(ctx, plan, o.directory, o.state)
		if err != nil {
			return client.Response{}, err
		}
		body, err := json.Marshal(result)
		return client.Response{Status: 200, Body: body}, err
	}
	if action != "text" || o.input == "" || o.state == "" {
		return client.Response{}, usage("runner text requires --input and --state (private directory)")
	}
	var in struct {
		Plan   client.TextProductionPlan `json:"plan"`
		Hermes client.HermesTextConfig   `json:"hermes"`
	}
	raw, err := readInputBytes(o.input)
	if err != nil {
		return client.Response{}, err
	}
	if _, err = canonjson.Canonicalize(raw); err != nil {
		return client.Response{}, usage("one canonicalizable JSON plan required")
	}
	if err = strictDecode(raw, &in); err != nil {
		return client.Response{}, err
	}
	backend, err := client.NewHermesTextBackend(ctx, in.Hermes)
	if err != nil {
		return client.Response{}, err
	}
	if in.Plan.BackendDigest == "" {
		in.Plan.BackendDigest = backend.Identity()
	}
	result, err := c.RunTextProduction(ctx, in.Plan, o.state, backend)
	if err != nil {
		return client.Response{}, err
	}
	body, err := json.Marshal(result)
	return client.Response{Status: 200, Body: body}, err
}
