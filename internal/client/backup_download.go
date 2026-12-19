package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/errcode"
)

var errResumeRange = errors.New("client: server did not honor the requested resume range")

func checkBackupFile(f *os.File, expected os.FileInfo) error {
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(st, expected) || !privateBackupIdentity(f, st) {
		return errors.New("client: private single-link backup file required")
	}
	return checkPinnedOutputPrivate(f)
}

// DownloadBackup redeems the exact approval anew on every invocation. Neither
// the short-lived permit nor the session is stored in the partial's metadata.
func (c *Client) DownloadBackup(ctx context.Context, job string, in BackupDownloadInput, key, output string) (Response, error) {
	dir, name := filepath.Split(output)
	if dir == "" {
		dir = "."
	}
	if SafeRelative(name) != nil {
		return Response{}, errors.New("client: safe backup output filename required")
	}
	// Reuse the client state directory policy. In particular, a new Windows
	// directory needs an explicit user-only ACL. Never repair an existing ACL.
	dir, err := filepath.Abs(dir)
	if err != nil || importPrivateDirectory(dir) != nil {
		return Response{}, errors.New("client: private backup directory without symlinks required")
	}
	root, err := openWorksetRoot(dir, false)
	if err != nil || root == nil {
		return Response{}, errors.New("client: cannot pin backup directory")
	}
	defer root.Close()
	parent, err := root.Open(".")
	if err != nil {
		return Response{}, errors.New("client: cannot inspect private backup directory")
	}
	defer parent.Close()
	if checkPinnedOutputPrivate(parent) != nil {
		return Response{}, errors.New("client: private backup directory required")
	}
	r, err := c.BackupDownloadLink(ctx, job, in, key)
	if err != nil {
		return Response{}, err
	}
	var link DownloadLink
	if r.Decode(&link) != nil || link.Size <= 0 || !link.ExpiresAt.After(time.Now()) {
		return Response{}, errors.New("client: invalid or expired backup download approval")
	}
	g := DownloadGrant{SHA256: link.SHA256, Size: link.Size}
	err = c.receiveDownload(ctx, g, root, name, job, func(headers http.Header) (*http.Response, error) {
		// Only the exact route validated and constructed by BackupDownloadLink.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
		if err != nil {
			return nil, errors.New("client: invalid package route")
		}
		if headers.Get("Range") != "" {
			if !link.Range {
				return nil, errResumeRange
			}
			req.Header.Set("Range", headers.Get("Range"))
			req.Header.Set("If-Range", `"`+link.SHA256+`"`)
		}
		c.authorize(req)
		token := link.Headers["X-Lantai-Backup-Download"]
		req.Header.Set("X-Lantai-Backup-Download", token)
		res, err := c.recovery.Do(req)
		if err != nil {
			return nil, safeNetworkError(ctx, err)
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			defer res.Body.Close()
			if res.StatusCode == http.StatusRequestedRangeNotSatisfiable {
				return nil, errResumeRange
			}
			raw, _ := io.ReadAll(io.LimitReader(res.Body, MaxJSONBytes))
			return nil, c.responseError(res.StatusCode, raw, token)
		}
		if res.Header.Get("ETag") != `"`+link.SHA256+`"` || res.Header.Get("X-Lantai-Content-SHA256") != link.SHA256 || res.Header.Get("Content-Encoding") != "" {
			res.Body.Close()
			return nil, errResumeRange
		}
		return res, nil
	})
	if errors.Is(err, errResumeRange) {
		return Response{}, errcode.New(errcode.RefMismatch, "下载未完成，无法确认原包或服务不支持安全断点，已停止追加。请保留现场，核对原任务并换空目标重新下载同一包。").WithDetails(errcode.Detail{Reason: "backup_resume_unavailable"})
	}
	if err != nil {
		return Response{}, err
	}
	if syncPinnedOutputDirectory(root) != nil || checkWorksetRoot(dir, root) != nil {
		return Response{}, errors.New("client: download destination could not be confirmed")
	}
	body, err := json.Marshal(map[string]any{"job_id": job, "sha256": link.SHA256, "size": link.Size, "delivery_state": "saved_pending_verification", "hint": "已落盘，大小和传输 SHA-256 匹配。请用 lantai backup-verify -backup FILE 校验完整包。"})
	return Response{Status: http.StatusOK, Body: body}, err
}
