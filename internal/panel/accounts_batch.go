// accounts_batch.go 账号的批量导入与批量操作。
//
// 两个场景都很具体：
//
//	批量导入  手上十几个号的 token（裸串 / JSON / CSV / 授权回调链接）要一次进池，
//	          以前只能一条条粘、一条条等校验。逐条独立——一行坏不该拖垮其余行。
//	批量操作  清死号、整批摘流量、整批签到。删除仍是逐个备份后删文件，不做
//	          「先全删再报错」那种半途状态。
package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// batchImportLimit 是单次导入的条数上限。
//
// 每条都要打一次上游 user_info（约 1-2s），50 条 × 3 并发 ≈ 30s，留足 150s
// 总超时。再大就不该走面板同步请求了——那是脚本的活。
const batchImportLimit = 50

type importItem struct {
	Line    int    // 原始行号（1 起）：报错时用户能直接对到粘贴框里的位置
	Kind    string // json / token / callback / csv / invalid / skip
	Preview string // 回显用，绝不带完整 token
	code    string // callback 的授权码
	body    []byte // json / token / csv 转成的账号 JSON
	err     string // kind=invalid 时的原因
}

type batchImportResult struct {
	Line     int    `json:"line"`
	Kind     string `json:"kind"`
	Input    string `json:"input"`
	OK       bool   `json:"ok"`
	UID      string `json:"uid,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Updated  bool   `json:"updated,omitempty"`
	Error    string `json:"error,omitempty"`
}

type batchActionResult struct {
	UID   string `json:"uid"`
	OK    bool   `json:"ok"`
	Note  string `json:"note,omitempty"`
	Error string `json:"error,omitempty"`
}

// ---------------------------------------------------------------------------
// 解析

// parseImportItems 把整段粘贴内容拆成待导入项。
//
// 支持四种形态混排（一行一条，也可整段贴一个 JSON 数组）：
//
//	{"access_token":"…","refresh_token":"…"}     账号 JSON
//	uid,access_token[,refresh_token]              CSV（表头行自动跳过）
//	office-racco://auth/callback?code=…           授权回调链接
//	eyJhbGciOi…                                   裸 access_token
func parseImportItems(text string) ([]importItem, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, errors.New("内容为空")
	}
	// 整段 JSON 数组：从客户端批量导出时常见。
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
			items := make([]importItem, 0, len(arr))
			for i, raw := range arr {
				items = append(items, importItem{
					Line: i + 1, Kind: "json", Preview: previewOf(string(raw)), body: raw,
				})
			}
			return items, nil
		}
	}
	// 整段单个 JSON 对象（可能被格式化成了多行）。
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return []importItem{{Line: 1, Kind: "json", Preview: previewOf(trimmed), body: []byte(trimmed)}}, nil
	}

	items := make([]importItem, 0, 8)
	for i, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		item := parseImportLine(line)
		item.Line = i + 1
		items = append(items, item)
	}
	return items, nil
}

func parseImportLine(line string) importItem {
	preview := previewOf(line)

	// 授权回调链接。判断顺序在 token 之前：链接里也可能带 "://"。
	if code, _, ok := upstream.ParseCallbackCode(line); ok && looksLikeCallback(line) {
		return importItem{Kind: "callback", Preview: preview, code: code}
	}
	// 单行 JSON。
	if strings.HasPrefix(line, "{") {
		if !json.Valid([]byte(line)) {
			return importItem{Kind: "invalid", Preview: preview,
				err: "JSON 不完整（对象跨了多行？压成一行，或整段贴整个对象）"}
		}
		return importItem{Kind: "json", Preview: preview, body: []byte(line)}
	}
	// CSV。
	if strings.Contains(line, ",") {
		return parseCSVLine(line, preview)
	}
	// 裸 token。
	if len(line) >= 20 && !strings.ContainsAny(line, " \t") {
		body, _ := json.Marshal(map[string]string{"access_token": line})
		return importItem{Kind: "token", Preview: preview, body: body}
	}
	return importItem{Kind: "invalid", Preview: preview, err: "无法识别：既不是 token / JSON，也不是 CSV 或授权链接"}
}

// parseCSVLine 处理 uid,access[,refresh] 与 access,refresh 两种列序。
//
// 列序靠第一列判断：纯数字 ⇒ uid 在前；否则当 access_token 在前。
// 表头行（uid,access_token,…）返回 skip，不计入结果也不报错。
func parseCSVLine(line, preview string) importItem {
	cols := strings.Split(line, ",")
	for i := range cols {
		cols[i] = strings.TrimSpace(cols[i])
	}
	if len(cols) < 2 {
		return importItem{Kind: "invalid", Preview: preview, err: "CSV 至少要有两列"}
	}
	if isCSVHeader(cols) {
		return importItem{Kind: "skip", Preview: preview}
	}
	payload := map[string]string{}
	switch {
	case isDigits(cols[0]):
		payload["uid"] = cols[0]
		payload["access_token"] = cols[1]
		if len(cols) >= 3 && cols[2] != "" {
			payload["refresh_token"] = cols[2]
		}
	case len(cols) >= 3 && isDigits(cols[2]):
		// access,refresh,uid 这种导出顺序也见得到。
		payload["access_token"] = cols[0]
		payload["refresh_token"] = cols[1]
		payload["uid"] = cols[2]
	default:
		payload["access_token"] = cols[0]
		if cols[1] != "" {
			payload["refresh_token"] = cols[1]
		}
	}
	if payload["access_token"] == "" && payload["refresh_token"] == "" {
		return importItem{Kind: "invalid", Preview: preview, err: "CSV 里没有 token 列"}
	}
	body, _ := json.Marshal(payload)
	return importItem{Kind: "csv", Preview: preview, body: body}
}

func isCSVHeader(cols []string) bool {
	head := strings.ToLower(cols[0])
	return head == "uid" || head == "access_token" || head == "token" || head == "refresh_token"
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}

// previewOf 只回显开头一小段：结果列表要能对上「是哪一行」，但 token 不该
// 在面板响应和日志里完整出现。
func previewOf(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 24 {
		return s[:24] + "…"
	}
	return s
}

// ---------------------------------------------------------------------------
// 批量导入

func (p *Panel) importAccountsBatch(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Text string `json:"text"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := parseImportItems(payload.Text)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	real := make([]importItem, 0, len(items))
	for _, it := range items {
		if it.Kind != "skip" {
			real = append(real, it)
		}
	}
	if len(real) == 0 {
		writeErr(w, http.StatusBadRequest, "没有可导入的内容")
		return
	}
	if len(real) > batchImportLimit {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("单次最多 %d 条，请分批提交", batchImportLimit))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 150*time.Second)
	defer cancel()

	// 并发 3：每个号要打 user_info（可能还有 iam/confirm），并发再高容易触发
	// 上游风控，也快不了多少——瓶颈在上游。
	results := make([]batchImportResult, len(real))
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for i := range real {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = p.importOne(ctx, real[i])
		}(i)
	}
	wg.Wait()

	okCount := 0
	for _, res := range results {
		if res.OK {
			okCount++
		}
	}
	log.Printf("[panel] 批量导入：%d 条，成功 %d", len(real), okCount)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": okCount == len(real), "total": len(real), "succeeded": okCount, "results": results,
	})
}

func (p *Panel) importOne(ctx context.Context, item importItem) batchImportResult {
	res := batchImportResult{Line: item.Line, Kind: item.Kind, Input: item.Preview}
	if item.Kind == "invalid" {
		res.Error = item.err
		return res
	}
	var account *auth.Auth
	var err error
	if item.Kind == "callback" {
		account, err = p.cfg.Upstream.PrepareAccount(ctx, map[string]any{"code": item.code})
		if err != nil {
			res.Error = "授权码换票失败: " + err.Error()
			return res
		}
	} else {
		parsed, perr := auth.Parse(item.body)
		if perr != nil {
			res.Error = perr.Error()
			return res
		}
		account, err = p.cfg.Upstream.PrepareAccount(ctx, map[string]any{
			"access_token":  parsed.AccessToken,
			"refresh_token": parsed.RefreshToken,
			"uid":           parsed.UID,
			"nickname":      parsed.Nickname,
		})
		if err != nil {
			res.Error = "凭证校验失败: " + err.Error()
			return res
		}
	}
	if account == nil || account.UID == "" {
		res.Error = "无法确定账号 uid（票可能是未确认的 IAM 票）"
		return res
	}
	// 落盘 + 入池由 admitQuiet 内部串行（importMu）；换票阶段仍然并发。
	res.Updated = p.cfg.Pool.AuthByUID(account.UID) != nil
	if err := p.admitQuiet(account); err != nil {
		res.Error = err.Error()
		return res
	}
	res.OK, res.UID, res.Nickname = true, account.UID, account.Nickname
	return res
}

// ---------------------------------------------------------------------------
// 批量操作

func (p *Panel) accountsBatch(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Action string   `json:"action"`
		UIDs   []string `json:"uids"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	uids := dedupeUIDs(payload.UIDs)
	if len(uids) == 0 {
		writeErr(w, http.StatusBadRequest, "没有选中账号")
		return
	}
	if len(uids) > 200 {
		writeErr(w, http.StatusBadRequest, "单次最多 200 个账号")
		return
	}

	results := make([]batchActionResult, len(uids))
	switch payload.Action {
	case "remove":
		for i, uid := range uids {
			results[i] = batchActionResult{UID: uid}
			if err := p.removeAccount(uid); err != nil {
				results[i].Error = err.Error()
			} else {
				results[i].OK = true
			}
		}
	case "disable", "enable", "pause", "resume":
		for i, uid := range uids {
			results[i] = batchActionResult{UID: uid}
			var ok bool
			switch payload.Action {
			case "disable":
				ok = p.cfg.Pool.SetDisabled(uid, true)
			case "enable":
				ok = p.cfg.Pool.Revive(uid)
			case "pause":
				ok = p.cfg.Pool.SetPaused(uid, true)
			case "resume":
				ok = p.cfg.Pool.SetPaused(uid, false)
			}
			if ok {
				results[i].OK = true
			} else {
				results[i].Error = "账号不存在"
			}
		}
	case "checkin", "balance":
		if p.cfg.Scheduler == nil {
			writeErr(w, http.StatusNotImplemented, "调度器未启用")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
		defer cancel()
		// 签到/余额都要打上游，并发 4：再高上游会限流，串行则 20 个号要几分钟。
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for i, uid := range uids {
			wg.Add(1)
			go func(i int, uid string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				results[i] = p.batchUpstreamAction(ctx, payload.Action, uid)
			}(i, uid)
		}
		wg.Wait()
	default:
		writeErr(w, http.StatusBadRequest, "未知操作: "+payload.Action)
		return
	}

	okCount := 0
	for _, res := range results {
		if res.OK {
			okCount++
		}
	}
	log.Printf("[panel] 批量操作 %s：%d 个，成功 %d", payload.Action, len(uids), okCount)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": okCount == len(uids), "action": payload.Action,
		"total": len(uids), "succeeded": okCount, "results": results,
	})
}

func (p *Panel) batchUpstreamAction(ctx context.Context, action, uid string) batchActionResult {
	res := batchActionResult{UID: uid}
	if action == "checkin" {
		outcome, err := p.cfg.Scheduler.CheckinOne(ctx, uid)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.Note = outcome.Status
		if outcome.Message != "" {
			res.Note = outcome.Status + "：" + outcome.Message
		}
		// 签到结果里 failed 是业务失败（不是请求失败），同样要报出来。
		res.OK = outcome.Status != "failed"
		if !res.OK {
			res.Error = outcome.Message
		}
		return res
	}
	usage, err := p.cfg.Scheduler.RefreshOne(ctx, uid)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.OK = true
	res.Note = fmt.Sprintf("剩余 %d", usage.Remain)
	return res
}

// removeAccount 抽自单账号移除：批量删除要逐个备份，不能因为中间一个失败就
// 把已经删掉的文件「忘」在池里。
func (p *Panel) removeAccount(uid string) error {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return errors.New("账号不存在")
	}
	if a.FilePath != "" {
		if backup, err := backupAuthFile(a.FilePath, p.cfg.AuthDir); err == nil {
			log.Printf("[panel] 账号 %s 已移除，凭证备份在 %s", uid, backup)
		}
	}
	if err := a.Remove(); err != nil {
		return fmt.Errorf("删除文件失败: %w", err)
	}
	p.cfg.Pool.Remove(uid)
	return nil
}

func dedupeUIDs(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, uid := range in {
		uid = strings.TrimSpace(uid)
		if uid == "" || seen[uid] {
			continue
		}
		seen[uid] = true
		out = append(out, uid)
	}
	return out
}
