package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/errcode"
)

func TestBackupControlsFixedRoutesAndOriginalRequests(t *testing.T) {
	t.Setenv("LANTAI_SESSION_TOKEN", "synthetic-human-session")
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	for _, tc := range []struct{ action, method, path, body string }{
		{"start", "POST", "/api/v1/admin/backups", `{"grant_id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","timeout_seconds":0}`},
		{"resume", "POST", "/api/v1/admin/backups/" + id + "/resume", `{"grant_id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","drain_seconds":15,"timeout_seconds":60}`},
		{"schedule-set", "PUT", "/api/v1/admin/backups/schedule", `{"grant_id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","enabled":false,"timezone":"Asia/Shanghai","time":"02:30","revision":3}`},
		{"cancel", "POST", "/api/v1/admin/backups/" + id + "/cancel", `{}`},
		{"schedule-get", "GET", "/api/v1/admin/backups/schedule", ``},
	} {
		t.Run(tc.action, func(t *testing.T) {
			calls := 0
			origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != tc.method || r.URL.Path != tc.path || r.Header.Get("Authorization") != "Bearer synthetic-human-session" {
					t.Errorf("wrong method/path/auth: %s %s", r.Method, r.URL)
				}
				if tc.action == "start" || tc.action == "resume" || tc.action == "schedule-set" {
					if r.Header.Get("Idempotency-Key") != "original-key" {
						t.Error("original key lost")
					}
				}
				got, _ := io.ReadAll(r.Body)
				if tc.body != "" {
					var want, actual any
					if json.Unmarshal([]byte(tc.body), &want) != nil || json.Unmarshal(got, &actual) != nil || !reflect.DeepEqual(want, actual) {
						t.Errorf("original request fields changed: %s", got)
					}
				}
				respond(w, map[string]any{"accepted": true})
			})
			file := filepath.Join(t.TempDir(), "request.json")
			if tc.body != "" {
				assetDocumentRaw(t, file, tc.body)
			}
			args := []string{"backups", tc.action, "--id", id, "--input", file, "--idempotency-key", "original-key"}
			if exit, _, stderr := invoke(t, origin, args...); exit != 0 || stderr != "" || calls != 1 {
				t.Fatal(exit, stderr, calls)
			}
		})
	}
}

func assetDocumentRaw(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestBackupControlsRejectLocalErrorsWithoutRequests(t *testing.T) {
	t.Setenv("LANTAI_SESSION_TOKEN", "synthetic-session")
	requests := 0
	origin := serve(t, func(w http.ResponseWriter, r *http.Request) { requests++; t.Error("invalid request reached server") })
	file := filepath.Join(t.TempDir(), "request.json")
	assetDocumentRaw(t, file, `{"grant_id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","target":"/host/path"}`)
	for _, args := range [][]string{
		{"start", "--input", file},
		{"start", "--input", file, "--idempotency-key", "original"},
		{"resume", "--input", file, "--idempotency-key", "original", "--id", "../escape"},
		{"cancel", "--id", "../escape"},
		{"history", "--cursor", "01ARZ3NDEKTSV4RRFFQ69G5FAV"},
		{"history", "--explicit-completion", "--limit", "21"},
	} {
		if exit, _, stderr := invoke(t, origin, append([]string{"backups"}, args...)...); exit != 2 || !strings.Contains(stderr, "invalid") && !strings.Contains(stderr, "required") && !strings.Contains(stderr, "requires") && !strings.Contains(stderr, "unknown") {
			t.Fatal(args, exit, stderr)
		}
	}
	if requests != 0 {
		t.Fatal("local invalid requests were sent")
	}
}

func TestBackupDeliveryInterruptAndResume(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const session = "synthetic-session"
	t.Setenv("LANTAI_SESSION_TOKEN", session)
	payload := "synthetic recovery bytes"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	permit := strings.Repeat("d", 64)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(dir, 0700) != nil {
		t.Fatal("private test root")
	}
	input := filepath.Join(dir, "grant.json")
	output := filepath.Join(dir, "private", "download.lantai")
	assetDocumentRaw(t, input, fmt.Sprintf(`{"grant_id":%q,"package_sha256":%q}`, id, digest))
	const path = "/api/v1/admin/backups/" + id
	mode := "unpublished"
	gets := 0
	origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+session {
			t.Error("wrong session")
		}
		switch r.URL.Path {
		case path:
			if mode == "unpublished" {
				respond(w, map[string]any{"id": id, "state": "failed", "error": "backup_package_stage_publish_operation_unsupported"})
			} else {
				respond(w, map[string]any{"id": id, "state": "complete", "package": map[string]any{"size": len(payload), "sha256": digest}})
			}
		case path + "/download-request":
			if r.Method != "POST" || r.Header.Get("Idempotency-Key") != "same-approval" {
				t.Error("lost approval identity")
			}
			if mode == "revoked" {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(errcode.New(errcode.Forbidden, "revoked").Envelope(""))
				return
			}
			if mode == "timeout" {
				http.Error(w, dir+permit, http.StatusGatewayTimeout)
				return
			}
			respond(w, map[string]any{"download_token": permit, "range": mode != "unsupported", "expires_at": time.Now().Add(time.Minute), "package": map[string]any{"size": len(payload), "sha256": digest}})
		case path + "/package":
			gets++
			if r.Method != "GET" || r.Header.Get("X-Lantai-Backup-Download") != permit {
				t.Error("missing download approval")
			}
			w.Header().Set("ETag", `"`+digest+`"`)
			w.Header().Set("X-Lantai-Content-SHA256", digest)
			if mode == "interrupt" {
				w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
				io.WriteString(w, payload[:4])
				return
			}
			if r.Header.Get("Range") != "bytes=4-" || r.Header.Get("If-Range") != `"`+digest+`"` {
				t.Error("unsafe resume")
			}
			if mode == "ignored" {
				io.WriteString(w, payload)
				return
			}
			if mode == "changed" {
				w.Header().Set("ETag", `"wrong"`)
			}
			start := 4
			if mode == "wrong-range" {
				start = 3
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			io.WriteString(w, payload[4:])
		default:
			t.Error("unexpected request or new backup")
		}
	})
	check := func(action, expected string, success bool) {
		t.Helper()
		exit, out, stderr := invoke(t, origin, "backups", action, "--id", id, "--output", output, "--input", input, "--idempotency-key", "same-approval")
		if (exit == 0) != success || !strings.Contains(out+stderr, expected) {
			t.Fatalf("%s: %d %s %s", mode, exit, out, stderr)
		}
		for _, s := range []string{permit, session, dir} {
			if strings.Contains(out+stderr, s) {
				t.Fatal("secret/path leaked")
			}
		}
	}
	check("show", "package_unpublished", true)
	mode = "timeout"
	check("download", "backup_gateway_unconfirmed", false)
	mode = "interrupt"
	check("download", "download_incomplete", false)
	check("show", "download_incomplete", true)
	meta, err := os.ReadFile(output + ".lantai-download.json")
	if err != nil || !strings.Contains(string(meta), id) || strings.Contains(string(meta), permit) || strings.Contains(string(meta), session) {
		t.Fatal("partial binding missing or sensitive metadata")
	}
	mode = "revoked"
	check("download", "FORBIDDEN", false)
	for _, m := range []string{"unsupported", "ignored", "changed", "wrong-range"} {
		mode = m
		check("download", "backup_resume_unavailable", false)
		raw, err := os.ReadFile(output + ".lantai-part")
		if err != nil || string(raw) != payload[:4] {
			t.Fatal("partial lost")
		}
	}
	mode = "resume"
	check("download", "saved_pending_verification", true)
	check("show", "saved_pending_verification", true)
	check("download", "saved_pending_verification", true)
	raw, err := os.ReadFile(output)
	if err != nil || string(raw) != payload || gets != 5 {
		t.Fatal("wrong bytes or extra GET", gets)
	}
	if err = os.Link(output, filepath.Join(dir, "extra-link")); err != nil {
		t.Fatal(err)
	}
	check("download", "download_incomplete", false)
	t.Setenv("LANTAI_SESSION_TOKEN", "")
	exit, _, stderr := invoke(t, origin, "backups", "show", "--id", id, "--session-file", filepath.Join(dir, "missing"))
	if exit == 0 || strings.Contains(stderr, dir) {
		t.Fatal("private session path leaked")
	}
}
