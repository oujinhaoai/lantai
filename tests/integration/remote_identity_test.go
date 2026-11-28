package integration

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/cli"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
)

// 仅初始本机管理员由 fixture 引导。项目授权、Agent 登记、凭据签发与会话兑换
// 全部走 CLI/REST/HumanGrant，证明没有依赖服务端数据库手工操作的使用缺口。
func TestRemoteIdentityAdministration(t *testing.T) {
	e := newEnv(t, storage.Config{}, transfer.Limits{})
	a := reopenApplication(t, e)
	s := remoteServers(t, a, true)
	target, err := url.Parse("http://" + s.Addresses.API)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var loseNext atomic.Bool
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode == 201 && resp.Request.URL.Path == "/api/v1/sessions/continue" && loseNext.CompareAndSwap(true, false) {
			_ = resp.Body.Close()
			return errors.New("synthetic loss after accepted continuation")
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(502) }
	gateway := httptest.NewServer(proxy)
	t.Cleanup(gateway.Close)
	work := t.TempDir()
	session := filepath.Join(work, "human.json")
	call := func(args ...string) []byte {
		t.Helper()
		var out, stderr bytes.Buffer
		args = append(args, "--server", gateway.URL, "--allow-http", "--session-file", session)
		if code := cli.Run(t.Context(), args, &out, &stderr); code != 0 {
			t.Fatalf("%s: %d %s", args[0], code, stderr.String())
		}
		return out.Bytes()
	}
	credentials := filepath.Join(work, "credentials.json")
	writeJSON(t, credentials, map[string]string{"name": "ada", "password": adminPassword, "code": e.fresh()})
	call("login", "--credentials-file", credentials)
	if data := call("project", "list"); bytes.Contains(data, []byte(e.project.ProjectID)) {
		t.Fatal("admin implicitly owns project")
	}
	n := 0
	execute := func(action authz.Action, command any) ([]byte, string) {
		t.Helper()
		n++
		input := filepath.Join(work, fmt.Sprintf("command-%d.json", n))
		body := map[string]any{"action": action, "command": command}
		writeJSON(t, input, body)
		var ch identity.Challenge
		if err := json.Unmarshal(call("identity", "challenge", "--input", input), &ch); err != nil {
			t.Fatal(err)
		}
		if ch.Summary == "" || ch.OperationID == "" {
			t.Fatal("challenge omitted server summary")
		}
		writeJSON(t, credentials, map[string]string{"code": e.fresh()})
		var grant identity.Grant
		if err := json.Unmarshal(call("identity", "verify", "--id", string(ch.ChallengeID), "--credentials-file", credentials), &grant); err != nil {
			t.Fatal(err)
		}
		body["grant_id"] = grant.GrantID
		writeJSON(t, input, body)
		secretFile := filepath.Join(work, fmt.Sprintf("secret-%d.json", n))
		out := call("identity", "execute", "--input", input, "--idempotency-key", fmt.Sprintf("remote-admin-%d", n), "--secret-file", secretFile)
		if bytes.Contains(out, []byte(`"secret"`)) || bytes.Contains(out, []byte(`"token"`)) {
			t.Fatal("one-time secret escaped to stdout")
		}
		return out, secretFile
	}
	var members struct {
		Revision int64 `json:"revision"`
	}
	if err := json.Unmarshal(call("identity", "members", "--project", string(e.project.ProjectID)), &members); err != nil {
		t.Fatal(err)
	}
	execute(identity.ActGrantProjectRole, &identity.SetProjectRole{ProjectID: e.project.ProjectID, ExpectedRevision: members.Revision, PrincipalID: e.admin.Context.PrincipalID, Role: identity.RoleOwner, Grant: true})
	if data := call("project", "list"); !bytes.Contains(data, []byte(e.project.ProjectID)) {
		t.Fatal("authorized project missing")
	}
	registered, _ := execute(identity.ActRegisterPrincipal, &identity.RegisterPrincipal{Kind: authz.Agent, Name: "cli@agent"})
	var registration struct {
		Result struct {
			ID ids.ID `json:"principal_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(registered, &registration); err != nil {
		t.Fatal(err)
	}
	if !registration.Result.ID.Valid() {
		t.Fatalf("registration missing identity: %s", registered)
	}
	var principal identity.Principal
	if err := json.Unmarshal(call("identity", "principal", "--id", string(registration.Result.ID)), &principal); err != nil {
		t.Fatal(err)
	}
	_, secretFile := execute(identity.ActIssueCredential, &identity.IssueCredential{PrincipalID: principal.ID, ExpectedRevision: principal.Revision, Scopes: []identity.Scope{identity.ScopeRead}, Projects: []ids.ID{e.project.ProjectID}})
	var issued struct {
		Secret string `json:"secret"`
	}
	if err := client.LoadState(secretFile, &issued); err != nil {
		t.Fatal(err)
	}
	if issued.Secret == "" {
		t.Fatal("credential was not saved")
	}
	token := filepath.Join(work, "agent-token")
	if err := client.WritePrivate(token, []byte(issued.Secret)); err != nil {
		t.Fatal(err)
	}
	session = filepath.Join(work, "agent-session.json")
	options := filepath.Join(work, "options.json")
	writeJSON(t, options, map[string]any{"ttl_seconds": 60})
	issuedSession := call("session", "exchange", "--token-file", token, "--input", options)
	var old struct {
		Session identity.SessionInfo `json:"session"`
	}
	if err := json.Unmarshal(issuedSession, &old); err != nil || !old.Session.SessionID.Valid() {
		t.Fatal("initial session missing", err)
	}
	if old.Session.CredentialExpiresAt == nil {
		t.Fatal("credential expiry missing")
	}
	if data := call("whoami"); !bytes.Contains(data, []byte(principal.ID)) {
		t.Fatal("agent credential exchanged wrong identity")
	}

	var localStatus struct {
		Status string `json:"status"`
		Source string `json:"source"`
	}
	if err := json.Unmarshal(call("session", "status"), &localStatus); err != nil || localStatus.Status != "active" || localStatus.Source != "server_verified" {
		t.Fatal("status should verify real server", err)
	}
	e.clk.Advance(2 * time.Minute)
	if err := json.Unmarshal(call("session", "status"), &localStatus); err != nil || localStatus.Status != "expired" || localStatus.Source != "server_rejected" {
		t.Fatal("expired status should retain server rejection", err)
	}
	request := func(id ids.ID, key string) []string {
		return []string{"session", "continue", "--token-file", token, "--id", string(id), "--ttl-seconds", strconv.Itoa(60), "--idempotency-key", key}
	}
	var got struct {
		Session     identity.SessionInfo `json:"session"`
		OperationID ids.ID               `json:"operation_id"`
		Replayed    bool                 `json:"replayed"`
		LocalStatus string               `json:"local_status"`
	}
	out := call(request(old.Session.SessionID, "continuation-accepted")...)
	if bytes.Contains(out, []byte(`"token"`)) {
		t.Fatal("session token escaped to stdout")
	}
	if err := json.Unmarshal(out, &got); err != nil || got.LocalStatus != "saved" || got.Replayed || got.Session.SessionID == old.Session.SessionID {
		t.Fatal("continuation failed", err)
	}
	newID, op := got.Session.SessionID, got.OperationID
	if err := json.Unmarshal(call(request(old.Session.SessionID, "continuation-accepted")...), &got); err != nil || !got.Replayed || got.LocalStatus != "saved" || got.Session.SessionID != newID || got.OperationID != op {
		t.Fatal("same-key replay should verify already-saved token", err)
	}
	loseNext.Store(true)
	var stdout, stderr bytes.Buffer
	args := append(request(newID, "continuation-lost"), "--server", gateway.URL, "--allow-http", "--session-file", session)
	if code := cli.Run(t.Context(), args, &stdout, &stderr); code == 0 || loseNext.Load() {
		t.Fatal("failed to simulate lost accepted response")
	}
	// Retry the exact same key; the actual server must acknowledge its durable
	// receipt without disclosing another token. Local state remains pending.
	if err := json.Unmarshal(call(request(newID, "continuation-lost")...), &got); err != nil || !got.Replayed || got.LocalStatus != "needs_reconciliation" || got.Session.SessionID == newID {
		t.Fatal("lost accepted response must remain unresolved; no reissued token", err)
	}
	var saved struct {
		Session identity.SessionInfo `json:"session"`
	}
	if err := client.LoadState(session, &saved); err != nil || saved.Session.SessionID != newID {
		t.Fatal("unresolved response must preserve old session file", err)
	}
	stdout.Reset()
	stderr.Reset()
	args = append(request(newID, "continuation-wrong-key"), "--server", gateway.URL, "--allow-http", "--session-file", session)
	if code := cli.Run(t.Context(), args, &stdout, &stderr); code == 0 {
		t.Fatal("pending original key must not be replaced")
	}
}
