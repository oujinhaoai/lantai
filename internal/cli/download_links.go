package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/oujinhaoai/lantai/internal/apiv1"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func backupsCommand(ctx context.Context, c *client.Client, action string, o options) (client.Response, error) {
	path := "/api/v1/admin/backups"
	switch action {
	case "overview", "":
	case "history":
		path += "/history"
		if o.explicitCompletion {
			if o.limit < 1 || o.limit > 20 || o.cursor != "" && !ids.ID(o.cursor).Valid() {
				return client.Response{}, usage("explicit backup history requires --limit 1..20 and an original job --cursor")
			}
			path += "?" + url.Values{"completion": {"explicit"}, "limit": {fmt.Sprint(o.limit)}, "cursor": {o.cursor}}.Encode()
		} else if o.cursor != "" {
			return client.Response{}, usage("history continuation requires --explicit-completion")
		}
	case "schedule-get":
		path += "/schedule"
	case "start", "resume", "schedule-set":
		if o.key == "" {
			return client.Response{}, usage("--idempotency-key is required; preserve the original approval, request and key")
		}
		if action == "resume" && !ids.ID(o.id).Valid() {
			return client.Response{}, usage("--id original backup job ULID is required")
		}
		raw, err := input(o.input)
		if err != nil {
			return client.Response{}, err
		}
		method := http.MethodPost
		if action == "schedule-set" {
			var in apiv1.BackupScheduleRequest
			if err := strictDecode(raw, &in); err != nil {
				return client.Response{}, err
			}
			path, method = path+"/schedule", http.MethodPut
		} else {
			var in apiv1.BackupRunRequest
			if err := strictDecode(raw, &in); err != nil {
				return client.Response{}, err
			}
			if action == "resume" {
				path += "/" + o.id + "/resume"
			}
		}
		// Forward original bytes: defaults and approval matching belong to core.
		return c.Do(ctx, method, path, raw, client.Options{IdempotencyKey: o.key})
	case "cancel":
		if !ids.ID(o.id).Valid() {
			return client.Response{}, usage("--id original backup job ULID is required")
		}
		return c.Do(ctx, http.MethodPost, path+"/"+o.id+"/cancel", struct{}{}, client.Options{})
	case "show", "download-link", "download":
		if !ids.ID(o.id).Valid() {
			return client.Response{}, usage("--id backup job ULID is required")
		}
		if action != "show" {
			if o.key == "" {
				return client.Response{}, usage("--idempotency-key is required")
			}
			raw, err := input(o.input)
			if err != nil {
				return client.Response{}, err
			}
			var in client.BackupDownloadInput
			if err = strictDecode(raw, &in); err != nil {
				return client.Response{}, err
			}
			if action == "download" {
				if o.output == "" {
					return client.Response{}, usage("--output FILE in a private directory is required")
				}
				return c.DownloadBackup(ctx, o.id, in, o.key, o.output)
			}
			return c.BackupDownloadLink(ctx, o.id, in, o.key)
		}
		path += "/" + o.id
	default:
		return client.Response{}, usage("backups requires overview, history, show, start, resume, cancel, schedule-get, schedule-set, download or download-link")
	}
	r, err := c.Do(ctx, http.MethodGet, path, nil, client.Options{})
	if err != nil || action != "show" {
		return r, err
	}
	return backupDelivery(r, o.id, o.output)
}

// Preserve the server job verbatim. Delivery describes local observations,
// never a new job state or an assertion about the package's restorability.
func backupDelivery(r client.Response, id, output string) (client.Response, error) {
	var job struct {
		ID      string `json:"id"`
		State   string `json:"state"`
		Error   string `json:"error"`
		Package *struct {
			Size int64 `json:"size"`
		} `json:"package"`
	}
	var fields map[string]json.RawMessage
	if r.Decode(&job) != nil || job.ID != id || r.Decode(&fields) != nil {
		return client.Response{}, errors.New("client: invalid backup job response")
	}
	state, hint := "publication_unconfirmed", "发布尚未确认。先查原任务终态，失败后修复原因并按原任务续办。"
	switch {
	case job.State == "complete" && job.Package == nil:
		state, hint = "snapshot_only", "旧快照缺少独立恢复材料。"
	case job.State == "complete" && job.Package.Size > 0:
		state, hint = "published", "原任务已发布。下载需本人批准，下载链接不能证明本地已保存。"
		if output != "" {
			st, err := os.Lstat(output)
			switch {
			case errors.Is(err, os.ErrNotExist), err == nil && st.Mode().IsRegular() && st.Size() < job.Package.Size:
				state, hint = "download_incomplete", "下载未完成。保留分片，核对原任务和摘要后重新下载同一包。"
			case err != nil || !st.Mode().IsRegular() || st.Size() != job.Package.Size:
				state, hint = "local_file_invalid", "本地文件无法读取、类型或大小不符。保留现场，停止恢复。"
			default:
				state, hint = "saved_pending_verification", "已落盘待校验。仅大小相符，请核对 SHA-256 并运行 lantai backup-verify -backup FILE。"
			}
		}
	case job.State == "failed" && strings.HasPrefix(job.Error, "backup_package_stage_publish_"):
		state, hint = "package_unpublished", "完整包未发布。保留快照和临时包，修复后以原任务 resume，服务会复验并复用唯一匹配包。"
	}
	fields["delivery_state"], _ = json.Marshal(state)
	fields["delivery_hint"], _ = json.Marshal(hint)
	var err error
	r.Body, err = json.Marshal(fields)
	return r, err
}

func backupCommandError(action string, err error) error {
	if err == nil {
		return nil
	}
	var api *client.APIError
	if errors.As(err, &api) {
		if api.Status == http.StatusGatewayTimeout || api.Status == http.StatusBadGateway {
			hint := "先查原任务和历史，写请求仅用原参数、批准及幂等键对账，不要另起全量。"
			if action == "download" || action == "download-link" {
				hint = "下载未完成。核对原任务后重试同一包，保留分片及原幂等键，不要新建备份。"
			}
			return errcode.New(errcode.StorageUnavailable, "网关超时或上游无响应，结果未确认。").WithHint(hint).WithDetails(errcode.Detail{Reason: "backup_gateway_unconfirmed"})
		}
		return err
	}
	var u *usageError
	if _, ok := errcode.As(err); ok || errors.As(err, &u) || errors.Is(err, context.Canceled) {
		return err
	}
	if action == "download" {
		return errcode.New(errcode.StorageUnavailable, "下载未完成或落盘未确认。请检查私有目录、批准和原任务，保留原分片并按同包同目标重试。").WithDetails(errcode.Detail{Reason: "download_incomplete"})
	}
	var path *os.PathError
	if errors.As(err, &path) {
		return errors.New("client: cannot read private backup input")
	}
	return err
}
