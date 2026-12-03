package server

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/xynogen/ogc/internal/config"
)

type adminAccount struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Masked  string `json:"masked_key"`
	Model   string `json:"model"`
	Enabled bool   `json:"enabled"`
}

type adminSession struct {
	Hash      string `json:"hash"`
	SessionID string `json:"session_id"`
	AccountID string `json:"account_id"`
	Model     string `json:"model"`
	LastSeen  int64  `json:"last_seen"`
}

func accountName(a config.Account, index int) string {
	if strings.TrimSpace(a.Name) != "" {
		return a.Name
	}
	return fmt.Sprintf("账号 %d", index+1)
}

func maskKey(key string) string {
	if len(key) < 9 {
		return "••••••••"
	}
	return key[:4] + "••••" + key[len(key)-4:]
}

func (s *sessionRouter) Admin(w http.ResponseWriter, r *http.Request) {
	if !localRequest(r) {
		http.Error(w, "admin UI is available from localhost only", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	_ = adminPage.Execute(w, nil)
}

func (s *sessionRouter) AdminAPI(w http.ResponseWriter, r *http.Request) {
	if !localRequest(r) {
		http.Error(w, "localhost only", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && !sameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	path := strings.TrimPrefix(r.URL.Path, "/admin/api/")
	switch {
	case r.Method == http.MethodGet && path == "state":
		s.adminState(w)
	case r.Method == http.MethodGet && path == "daily-usage":
		s.adminDailyUsage(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "sessions/") && strings.HasSuffix(path, "/preview"):
		hash := strings.TrimSuffix(strings.TrimPrefix(path, "sessions/"), "/preview")
		s.adminSessionPreview(w, hash)
	case r.Method == http.MethodPost && path == "accounts":
		s.adminAddAccount(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "accounts/"):
		s.adminEditAccount(w, r, strings.TrimPrefix(path, "accounts/"))
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "accounts/"):
		s.adminDeleteAccount(w, strings.TrimPrefix(path, "accounts/"))
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "sessions/"):
		s.adminMoveSession(w, r, strings.TrimPrefix(path, "sessions/"))
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func localRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && subtle.ConstantTimeCompare([]byte(strings.ToLower(u.Host)), []byte(strings.ToLower(r.Host))) == 1
}

func (s *sessionRouter) adminState(w http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	accounts := make([]adminAccount, 0, len(s.accounts))
	for i, a := range s.accounts {
		accounts = append(accounts, adminAccount{a.ID, accountName(a, i), maskKey(a.APIKey), a.Model, !a.Disabled})
	}
	discovered := discoverSessions(s.bindings)
	sessions := make([]adminSession, 0, len(s.bindings))
	for hash, b := range s.bindings {
		id := b.SessionID
		if id == "" {
			id = discovered[hash].ID
		}
		if id == "" {
			id = hash[:12] + "…"
		}
		lastSeen := b.LastSeen
		if discovered[hash].LastSeen > lastSeen {
			lastSeen = discovered[hash].LastSeen
		}
		sessions = append(sessions, adminSession{hash, id, b.Account, b.Model, lastSeen})
	}
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].LastSeen == sessions[j].LastSeen {
			return sessions[i].SessionID < sessions[j].SessionID
		}
		return sessions[i].LastSeen > sessions[j].LastSeen
	})
	models := make([]string, 0, len(s.cfg.Models))
	for id := range s.cfg.Models {
		models = append(models, id)
	}
	sort.Slice(models, func(i, j int) bool {
		iIn, iOut := displayedModelPrices(models[i])
		jIn, jOut := displayedModelPrices(models[j])
		if iIn != jIn {
			return iIn < jIn
		}
		if iOut != jOut {
			return iOut < jOut
		}
		return models[i] < models[j]
	})
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"accounts": accounts, "sessions": sessions, "models": models, "editable": os.Getenv("OGC_API_KEYS") == ""})
}

func displayedModelPrices(name string) (float64, float64) {
	return displayedModelPrice(name, "输入 $"), displayedModelPrice(name, "输出 $")
}

func displayedModelPrice(name, marker string) float64 {
	start := strings.Index(name, marker)
	if start < 0 {
		return 1e100
	}
	start += len(marker)
	end := strings.Index(name[start:], "/")
	if end < 0 {
		return 1e100
	}
	price, err := strconv.ParseFloat(name[start:start+end], 64)
	if err != nil {
		return 1e100
	}
	return price
}

type discoveredSession struct {
	ID       string
	LastSeen int64
}

func discoverSessions(wanted map[string]binding) map[string]discoveredSession {
	result := map[string]discoveredSession{}
	home, err := os.UserHomeDir()
	if err != nil {
		return result
	}
	root := filepath.Join(home, ".claude", "projects")
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(info.Name(), ".jsonl") {
			id := strings.TrimSuffix(info.Name(), ".jsonl")
			if len(id) == 36 && strings.Count(id, "-") == 4 {
				hash := digest(id)
				if _, ok := wanted[hash]; ok {
					result[hash] = discoveredSession{ID: id, LastSeen: info.ModTime().UnixMilli()}
				}
			}
		}
		return nil
	})
	return result
}

func (s *sessionRouter) adminSessionPreview(w http.ResponseWriter, hash string) {
	s.mu.Lock()
	b, ok := s.bindings[hash]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	id := b.SessionID
	if id == "" {
		id = discoverSessions(map[string]binding{hash: b})[hash].ID
	}
	preview := ""
	if id != "" {
		if home, err := os.UserHomeDir(); err == nil {
			matches, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", id+".jsonl"))
			if len(matches) > 0 {
				preview = sessionPreview(matches[0])
			}
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"preview": preview})
}

const previewTailBytes int64 = 512 << 10

func sessionPreview(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := info.Size() - previewTailBytes
	if start < 0 {
		start = 0
	}
	if _, err = f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	if start > 0 {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	lines := bytes.Split(data, []byte{'\n'})
	turns := make([]string, 0, 4)
	for i := len(lines) - 1; i >= 0 && len(turns) < 4; i-- {
		turn := previewTurn(lines[i])
		if turn != "" {
			turns = append(turns, turn)
		}
	}
	for i, j := 0, len(turns)-1; i < j; i, j = i+1, j-1 {
		turns[i], turns[j] = turns[j], turns[i]
	}
	return strings.Join(turns, "\n")
}

func previewTurn(line []byte) string {
	var row struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Message     struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &row) != nil || row.IsSidechain || (row.Type != "user" && row.Type != "assistant") {
		return ""
	}
	var text string
	if json.Unmarshal(row.Message.Content, &text) != nil {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(row.Message.Content, &blocks) != nil {
			return ""
		}
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Type == "text" && !strings.HasPrefix(strings.TrimSpace(block.Text), "<system-reminder>") {
				parts = append(parts, block.Text)
			}
		}
		text = strings.Join(parts, " ")
	}
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	runes := []rune(text)
	if len(runes) > 180 {
		text = string(runes[:180]) + "…"
	}
	if row.Type == "user" {
		return "你：" + text
	}
	return "Claude：" + text
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst interface{}) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

func (s *sessionRouter) adminAddAccount(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name, APIKey string }
	if !decodeJSON(w, r, &in) {
		return
	}
	in.Name, in.APIKey = strings.TrimSpace(in.Name), strings.TrimSpace(in.APIKey)
	if in.APIKey == "" {
		http.Error(w, "api_key is required", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.Name == "" {
		in.Name = fmt.Sprintf("账号 %d", len(s.accounts)+1)
	}
	defaultModel := config.DefaultAccountModel(s.cfg.Models)
	a := config.Account{ID: "key-" + digest(in.APIKey), Name: in.Name, APIKey: in.APIKey, Model: defaultModel}
	for _, existing := range s.accounts {
		if existing.ID == a.ID || existing.Name == a.Name {
			http.Error(w, "duplicate account name or key", http.StatusConflict)
			return
		}
	}
	next := append(append([]config.Account(nil), s.accounts...), a)
	if err := s.persistAccounts(next); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.accounts = next
	s.addRuntimeAccount(a)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(adminAccount{a.ID, a.Name, maskKey(a.APIKey), a.Model, true})
}

func (s *sessionRouter) adminEditAccount(w http.ResponseWriter, r *http.Request, id string) {
	var in struct {
		Name    string
		APIKey  string
		Model   string
		Enabled *bool
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := append([]config.Account(nil), s.accounts...)
	idx := -1
	for i := range next {
		if next[i].ID == id {
			idx = i
		}
	}
	if idx < 0 {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}
	if strings.TrimSpace(in.Name) != "" {
		next[idx].Name = strings.TrimSpace(in.Name)
	}
	if strings.TrimSpace(in.APIKey) != "" {
		next[idx].APIKey = strings.TrimSpace(in.APIKey)
	}
	if strings.TrimSpace(in.Model) != "" {
		model := strings.TrimSpace(in.Model)
		if _, ok := s.cfg.Models[model]; !ok {
			http.Error(w, "unknown model", http.StatusBadRequest)
			return
		}
		next[idx].Model = model
	}
	if in.Enabled != nil {
		next[idx].Disabled = !*in.Enabled
	}
	for i, a := range next {
		if i != idx && a.Name == next[idx].Name {
			http.Error(w, "duplicate account name", http.StatusConflict)
			return
		}
	}
	enabled := 0
	for _, a := range next {
		if !a.Disabled {
			enabled++
		}
	}
	if enabled == 0 {
		http.Error(w, "at least one account must remain enabled", http.StatusConflict)
		return
	}
	if err := s.persistAccounts(next); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.accounts = next
	if strings.TrimSpace(in.APIKey) != "" {
		for hash, b := range s.bindings {
			if b.Account == id {
				b.Fingerprint = digest(next[idx].APIKey)
				s.bindings[hash] = b
				if err := s.appendBinding(b); err != nil {
					s.poisoned = true
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
		}
		s.addRuntimeAccount(next[idx])
	}
	_ = json.NewEncoder(w).Encode(adminAccount{id, accountName(next[idx], idx), maskKey(next[idx].APIKey), next[idx].Model, !next[idx].Disabled})
}

func (s *sessionRouter) adminDeleteAccount(w http.ResponseWriter, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.bindings {
		if b.Account == id {
			http.Error(w, "move this account's sessions before deleting it", http.StatusConflict)
			return
		}
	}
	next := make([]config.Account, 0, len(s.accounts))
	for _, a := range s.accounts {
		if a.ID != id {
			next = append(next, a)
		}
	}
	if len(next) == len(s.accounts) {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}
	if len(next) == 0 {
		http.Error(w, "at least one account is required", http.StatusConflict)
		return
	}
	if err := s.persistAccounts(next); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.accounts = next
	delete(s.handlers, id)
	delete(s.breakers, id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *sessionRouter) adminMoveSession(w http.ResponseWriter, r *http.Request, hash string) {
	var in struct {
		AccountID string `json:"account_id"`
		Model     string `json:"model"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bindings[hash]
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	if in.AccountID == "" && in.Model == "" {
		http.Error(w, "account_id or model is required", http.StatusBadRequest)
		return
	}
	if in.AccountID != "" {
		var target *config.Account
		for i := range s.accounts {
			if s.accounts[i].ID == in.AccountID {
				target = &s.accounts[i]
			}
		}
		if target == nil {
			http.Error(w, "account not found", http.StatusNotFound)
			return
		}
		b.Account, b.Fingerprint = target.ID, digest(target.APIKey)
	}
	if in.Model != "" {
		model := strings.TrimSpace(in.Model)
		if _, ok := s.cfg.Models[model]; !ok {
			http.Error(w, "unknown model", http.StatusBadRequest)
			return
		}
		b.Model = model
	}
	if err := s.appendBinding(b); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.bindings[hash] = b
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *sessionRouter) appendBinding(b binding) error {
	data, _ := json.Marshal(b)
	f, err := os.OpenFile(s.path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(append(data, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

func (s *sessionRouter) persistAccounts(accounts []config.Account) error {
	if os.Getenv("OGC_API_KEYS") != "" {
		return fmt.Errorf("accounts are controlled by OGC_API_KEYS; unset it before editing")
	}
	data, err := os.ReadFile(s.cfg.ConfigPath)
	if err != nil {
		return err
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	raw["accounts"] = accounts
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.cfg.ConfigPath), ".ogc-config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(append(out, '\n'))
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmpName, s.cfg.ConfigPath); err == nil {
		return nil
	}
	// Windows cannot replace an existing file. Keep a recoverable backup while swapping.
	backup := s.cfg.ConfigPath + ".admin-backup"
	_ = os.Remove(backup)
	if err = os.Rename(s.cfg.ConfigPath, backup); err != nil {
		return err
	}
	if err = os.Rename(tmpName, s.cfg.ConfigPath); err != nil {
		_ = os.Rename(backup, s.cfg.ConfigPath)
		return err
	}
	_ = os.Remove(backup)
	return nil
}

var adminPage = template.Must(template.New("admin").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>OGC 账号与会话</title><style>
body{font:14px system-ui;margin:0;background:#f5f6f8;color:#18202a}.wrap{max-width:1100px;margin:32px auto;padding:0 18px}h1{font-size:24px}section{background:white;border:1px solid #ddd;border-radius:12px;padding:18px;margin:16px 0}table{width:100%;border-collapse:collapse}th,td{text-align:left;padding:10px;border-bottom:1px solid #eee}input,select,button{padding:8px;border:1px solid #bbb;border-radius:7px}button{cursor:pointer;background:#fff}.primary{background:#1769e0;color:white;border-color:#1769e0}.danger{color:#b00020}.muted{color:#68707b}.row{display:flex;gap:8px;flex-wrap:wrap}.grow{flex:1;min-width:180px}.account-name{display:flex;align-items:center;gap:10px}.account-name input[type=checkbox]{width:18px;height:18px;cursor:pointer}.account-name input[type=text]{min-width:150px}.icon-button{font-size:17px;line-height:1;padding:7px 9px}.session-preview{position:relative;display:inline-block;cursor:help}.session-preview[data-preview]:hover:after,.session-preview[data-preview]:focus:after{content:attr(data-preview);position:absolute;z-index:20;left:0;top:calc(100% + 8px);width:min(480px,75vw);padding:10px 12px;border-radius:8px;background:#18202a;color:#fff;white-space:pre-wrap;line-height:1.45;box-shadow:0 6px 24px #0004;pointer-events:none}#msg{position:fixed;right:20px;bottom:20px;background:#222;color:#fff;padding:10px 14px;border-radius:8px;display:none}@media(max-width:650px){.optional{display:none}}
dialog{width:min(820px,90vw);max-height:85vh;overflow:auto;border:0;border-radius:12px;padding:24px}dialog::backdrop{background:#0007}#usageConfig{white-space:pre-wrap;overflow-wrap:anywhere;background:#f5f6f8;padding:16px;border-radius:8px}dialog p{line-height:1.6}dialog label{display:inline-block;margin:8px}
body{font:14px/1.5 system-ui,-apple-system,BlinkMacSystemFont,"PingFang SC",sans-serif;background:#f1f5f9;color:#243247}
.wrap{max-width:1280px;margin:0 auto;padding:32px 24px 48px}.page-heading{display:flex;justify-content:space-between;align-items:center;gap:16px;flex-wrap:wrap;margin-bottom:24px}.page-heading h1{margin:0;font-size:25px;font-weight:700;letter-spacing:-.5px}.page-heading p{margin:5px 0 0;font-size:13px}.page-actions{display:flex;gap:10px;align-items:center;flex-wrap:wrap}
.wrap section{background:#fff;border:1px solid #d6e0eb;border-radius:12px;padding:20px 22px 22px;margin:20px 0;box-shadow:0 2px 6px #17243808}.section-heading{display:flex;gap:12px;justify-content:space-between;align-items:center;flex-wrap:wrap;margin-bottom:16px}.section-heading h2{font-size:18px;font-weight:650;margin:0}.section-heading p{font-size:12px;margin:3px 0 0;color:#68768b}
input,select,button{font:inherit;box-sizing:border-box;color:#243247;border:1px solid #bdcbdc;border-radius:7px;background:#fff;min-height:36px;padding:7px 10px;transition:border-color .15s,background .15s,box-shadow .15s}input::placeholder{color:#8795a9}input:focus,select:focus,button:focus-visible{outline:2px solid #bae0ff;outline-offset:1px;border-color:#2575d8}button{font-weight:550}button:hover{background:#edf2f8}.primary{background:#1769e0;color:#fff;border-color:#1769e0}.primary:hover{background:#125bbc}.muted{color:#68768b}
.wrap table{border-collapse:separate;border-spacing:0;width:100%;border:1px solid #cbd5e1;border-radius:8px;font-size:13px;line-height:1.45;table-layout:auto;font-variant-numeric:tabular-nums}
.wrap th,.wrap td{padding:10px 12px;text-align:left;border:0;border-right:1px solid #d9e2ec;border-bottom:1px solid #d9e2ec;vertical-align:middle}.wrap th{background:#e3eaf4;color:#37475c;font-weight:650;white-space:nowrap}.wrap th:first-child{border-radius:7px 0 0 0}.wrap th:last-child{border-radius:0 7px 0 0}.wrap td:last-child,.wrap th:last-child{border-right:0}.wrap tbody tr:last-child td{border-bottom:0}.wrap tbody tr:last-child td:first-child{border-radius:0 0 0 7px}.wrap tbody tr:last-child td:last-child{border-radius:0 0 7px 0}.wrap tbody tr:nth-child(even){background:#f7f9fc}.wrap tbody tr:hover{background:#eaf2ff}
.wrap .account-name{gap:10px}.wrap .account-name input[type=checkbox]{min-height:0;accent-color:#1769e0;flex-shrink:0}.wrap .account-name input[type=text]{min-width:110px;width:100%;max-width:230px}.wrap td select{width:100%;max-width:100%;font-size:13px}.wrap td code{font:12px/1.5 ui-monospace,SFMono-Regular,Menlo,monospace;color:#315578;overflow-wrap:anywhere}.wrap .icon-button{min-width:36px;background:#fff5f5;border-color:#f0c4c4}.wrap .icon-button:hover{background:#fee2e2}.wrap .account-add{display:flex;gap:8px;min-width:280px;max-width:520px;flex:1}.wrap .account-add input{min-width:0;flex:1}.wrap #filter{width:min(310px,100%)}.wrap .session-table td:nth-child(2){white-space:nowrap;color:#475569}.wrap .session-table td:first-child{max-width:360px}.wrap .session-table td:nth-child(3){min-width:115px}.wrap .session-table td:nth-child(4){min-width:235px}.wrap .account-table th:last-child,.wrap .account-table td:last-child{text-align:center;width:52px}
#usageDialog{box-shadow:0 20px 70px #17243840;color:#243247}#usageDialog h2{margin:0;font-size:21px}#usageConfig{background:#f1f5f9;border:1px solid #d9e2ec;font:13px/1.55 ui-monospace,SFMono-Regular,Menlo,monospace}
@media(max-width:850px){.wrap{padding:20px 14px}.wrap section{padding:16px 12px}.wrap table{min-width:680px}.main-table-scroll{overflow-x:auto;padding-bottom:3px}.wrap .account-add{min-width:0}.wrap .session-table td:first-child{max-width:220px}.page-heading{gap:12px}}
#dailyDialog{box-sizing:border-box;width:min(1280px,95vw);height:min(800px,90vh);max-height:90vh;padding:24px 28px;background:#fff;box-shadow:0 20px 70px #17243840;color:#243247;font:14px/1.5 system-ui,-apple-system,BlinkMacSystemFont,"PingFang SC",sans-serif;overflow:hidden;overscroll-behavior:contain}
#dailyDialog[open]{display:flex;flex-direction:column}#dailyDialog>*:not(.daily-scroll){flex-shrink:0}html:has(#dailyDialog[open]),body:has(#dailyDialog[open]){overflow:hidden;overscroll-behavior:none}
#dailyDialog h2{margin:0;font-size:21px;letter-spacing:-.3px}#dailyDialog .daily-toolbar{display:flex;align-items:center;gap:10px;flex-wrap:wrap;margin:18px 0 8px}#dailyDialog .daily-toolbar label{margin:0;display:flex;align-items:center;gap:8px}#dailyDialog button:disabled{opacity:.5;cursor:not-allowed}
#dailyDialog .daily-note{font-size:12px;color:#68768b;margin:8px 0}#dailyStatus{font-size:12px;min-height:18px;margin:8px 0}.daily-scroll{flex:1 1 0;min-height:0;min-width:0;overflow:auto;overscroll-behavior:contain;scrollbar-gutter:stable;border:1px solid #cbd5e1;border-radius:8px;touch-action:pan-x pan-y}
@media(max-height:560px){#dailyDialog{height:96vh;max-height:96vh;padding:12px 16px}#dailyDialog .daily-toolbar{margin:6px 0}#dailyDialog .daily-note,#dailyStatus{margin:4px 0}}
#dailyTable{border-collapse:separate;border-spacing:0;min-width:750px;margin:0;font-size:13px;line-height:1.4;font-variant-numeric:tabular-nums}
#dailyTable th,#dailyTable td{padding:10px 14px;text-align:right;white-space:nowrap;border:0;border-right:1px solid #d9e2ec;border-bottom:1px solid #d9e2ec}
#dailyTable th:last-child,#dailyTable td:last-child{border-right:0}#dailyTable thead th{position:sticky;background:#edf2f8;text-align:center;font-weight:650;color:#37475c;z-index:2}
#dailyTable thead tr:first-child th{top:0;height:22px;background:#e3eaf4}#dailyTable thead tr:nth-child(2) th{top:43px;height:20px;font-size:12px}
#dailyTable tbody td:first-child,#dailyTable tfoot td:first-child{text-align:left;color:#475569;font-weight:550}#dailyTable tbody tr:nth-child(even){background:#f7f9fc}#dailyTable tbody tr:hover{background:#eaf2ff}
#dailyTable .total-col{background:#edf4ff;font-weight:650;color:#1d4f91}#dailyTable tfoot td{position:sticky;bottom:0;z-index:1;background:#e3eaf4;font-weight:700;border-top:2px solid #94a8c2;border-bottom:0}#dailyTable tfoot .total-col{background:#dce9ff}
</style></head><body><main class="wrap"><header class="page-heading"><div><h1>OGC 账号与会话</h1><p class="muted">Key 仅显示首尾字符 · 会话改绑从下一次请求生效</p></div><div class="page-actions"><button onclick="openUsage()">Claude Code 接入</button><button class="primary" onclick="openDailyUsage()">用量统计</button></div></header>
<section><div class="section-heading"><div><h2>账号</h2><p>管理 API Key 及默认模型</p></div><div class="account-add"><input id="key" class="grow" type="password" placeholder="输入新账号的 API key"><button class="primary" onclick="addAccount()">添加账号</button></div></div><div class="main-table-scroll"><table class="account-table"><thead><tr><th>启用与名称</th><th>Key</th><th>默认模型</th><th>操作</th></tr></thead><tbody id="accounts"></tbody></table></div></section>
<section><div class="section-heading"><div><h2>会话绑定</h2><p>查看会话活动及调整账号、模型</p></div><input id="filter" placeholder="搜索 session ID" oninput="renderSessions()"></div><div class="main-table-scroll"><table class="session-table"><thead><tr><th>Session ID</th><th>最后通讯时间</th><th>账号</th><th>真实模型</th></tr></thead><tbody id="sessions"></tbody></table></div></section></main><div id="msg"></div>
<dialog id="usageDialog" aria-labelledby="usageTitle"><div class="row"><h2 id="usageTitle" class="grow">Claude Code 接入</h2><button onclick="document.getElementById('usageDialog').close()">关闭</button></div>
<p>先启动 OGC，在本页面添加并启用账号。把下方 YOUR_API_KEY 替换为已添加账号的 Key，不要填掩码。</p>
<p>模型名输入具体模型名称或 ID，即固定使用该模型；输入 <code>automodel</code>，由 admin 决定最终模型。新会话使用账号默认模型，已有会话在“会话绑定 → 真实模型”中调整；修改默认模型不会覆盖已有会话。固定模型与会话绑定冲突时请新建会话。</p>
<label>模型 <input id="usageModel" value="automodel" list="usageModels" oninput="renderUsage()"><datalist id="usageModels"></datalist></label>
<label>配置格式 <select id="usageFormat" onchange="renderUsage()"><option value="sh">macOS / Linux 启动命令</option><option value="ps">Windows PowerShell 启动命令</option><option value="json">settings.json</option></select></label>
<pre id="usageConfig" tabindex="0"></pre><button class="primary" onclick="copyUsage()">复制配置</button>
<p>终端命令在当前窗口执行后启动 Claude Code。JSON 合并到 ~/.claude/settings.json（Windows 为 %USERPROFILE%\.claude\settings.json），保留原有设置，重启 Claude Code；先清除外部环境中的 ANTHROPIC_AUTH_TOKEN。每个新会话应使用独立的 x-opencode-session，续用同一会话时保留该值；JSON 中 SESSION_ID 请自行替换。</p>
<p>本机已有 claude_opencode 脚本时可直接运行：默认 automodel，自动生成会话 ID。临时固定模型可运行 claude_opencode --model 具体模型ID。配置不包含真实 Key；请自行替换后使用。</p></dialog>
<dialog id="dailyDialog"><div class="row"><h2 class="grow">每日用量统计</h2><button onclick="dailyDialog.close()">关闭</button></div><div class="daily-toolbar"><label>时间范围 <select id="dailyRange" onchange="loadDailyUsage()"><option value="7d">最近7天</option><option value="30d" selected>最近30天</option><option value="90d">最近90天</option></select></label><button onclick="loadDailyUsage()">刷新</button><button id="dailyExport" class="primary" onclick="exportDailyUsage()" disabled>导出 CSV</button></div><p class="daily-note">日期按 UTC 统计 · Token 包含输入、输出与缓存读写 · 费用为官方返回的 USD 金额 · 每列对应账号所属工作区</p><p id="dailyStatus" class="muted" aria-live="polite"></p><div class="daily-scroll" id="dailyScroll" tabindex="0" aria-label="每日用量表格，可滚动"><table id="dailyTable"></table></div></dialog>
<script>
function openDailyUsage(){dailyDialog.showModal();dailyScroll.focus({preventScroll:true});loadDailyUsage()}
dailyDialog.addEventListener('wheel',e=>{if(!dailyScroll.contains(e.target)&&e.deltaY){e.preventDefault();dailyScroll.scrollTop+=e.deltaY*(e.deltaMode===1?16:e.deltaMode===2?dailyScroll.clientHeight:1)}},{passive:false});
let dailyRequest=0,dailyCSV=null;
const dailyFmt=n=>n.toLocaleString('en-US'),dailyMoney=n=>'$'+(n/1e8).toLocaleString('en-US',{minimumFractionDigits:2,maximumFractionDigits:4});
function exportDailyUsage(){if(!dailyCSV)return;const quote=v=>{let s=String(v??'');if(/^[=+\-@\t\r]/.test(s))s="'"+s;return '"'+s.replace(/"/g,'""')+'"'};const csv='\uFEFF'+dailyCSV.rows.map(r=>r.map(quote).join(',')).join('\r\n');const url=URL.createObjectURL(new Blob([csv],{type:'text/csv;charset=utf-8'}));const link=document.createElement('a');link.href=url;link.download='ogc-usage-'+dailyCSV.range+'-'+dailyCSV.date+'.csv';link.click();setTimeout(()=>URL.revokeObjectURL(url),1000)}
async function loadDailyUsage(){
  const seq=++dailyRequest;dailyCSV=null;dailyExport.disabled=true;dailyStatus.textContent='正在查询官方用量…';dailyTable.innerHTML='';
  try{
    const range=dailyRange.value,a=await api('daily-usage?range='+range);if(seq!==dailyRequest)return;
    const dates=Array.from({length:parseInt(range)},(_,i)=>{let d=new Date();d.setUTCDate(d.getUTCDate()-i);return d.toISOString().slice(0,10)});
    const columns=a.concat([{name:'合计'}]),totals=a.map(()=>[0,0]),all=[0,0],complete=a.every(x=>!x.error);
    const rows=[['日期 (UTC)',...columns.flatMap(x=>[x.name+' Token',x.name+' 费用 (USD)'])]];
    const pair=(t,c)=>[t,(c/1e8).toFixed(8)];
    const cells=(data,total=false)=>{const cls=total?' class="total-col"':'';return data?'<td'+cls+'>'+dailyFmt(data[0])+'</td><td'+cls+'>'+dailyMoney(data[1])+'</td>':'<td'+cls+'>—</td><td'+cls+'>—</td>'};
    let html='<thead><tr><th rowspan="2">日期 (UTC)</th>'+columns.map((x,i)=>'<th colspan="2"'+(i===a.length?' class="total-col"':'')+'>'+esc(x.name)+'</th>').join('')+'</tr><tr>'+columns.map((x,i)=>'<th'+(i===a.length?' class="total-col"':'')+'>Token</th><th'+(i===a.length?' class="total-col"':'')+'>费用 (USD)</th>').join('')+'</tr></thead><tbody>';
    for(const date of dates){
      const sum=[0,0],row=[date];html+='<tr><td>'+date+'</td>';
      a.forEach((x,i)=>{if(x.error){html+=cells(null);row.push('','');return}const d=x.days[date]||{tokens:0,cost_micro_cents:0};const p=[d.tokens,d.cost_micro_cents];totals[i][0]+=p[0];totals[i][1]+=p[1];sum[0]+=p[0];sum[1]+=p[1];html+=cells(p);row.push(...pair(...p))});
      all[0]+=sum[0];all[1]+=sum[1];html+=cells(complete?sum:null,true)+'</tr>';row.push(...(complete?pair(...sum):['','']));rows.push(row);
    }
    html+='</tbody><tfoot><tr><td>期间总计</td>'+a.map((x,i)=>cells(x.error?null:totals[i])).join('')+cells(complete?all:null,true)+'</tr></tfoot>';
    rows.push(['期间总计',...a.flatMap((x,i)=>x.error?['','']:pair(...totals[i])),...(complete?pair(...all):['',''])]);
    dailyTable.innerHTML=html;dailyCSV={rows,range,date:dates[0]};dailyExport.disabled=false;
    dailyStatus.textContent=complete?'更新时间：'+new Date().toLocaleString('zh-CN'):a.filter(x=>x.error).map(x=>x.name+'：'+x.error).join('；')+'。缺失数据不计为0，合计暂不可用。';
  }catch(e){if(seq===dailyRequest)dailyStatus.textContent='查询失败：'+e.message}
}
function openUsage(){document.getElementById('usageModels').innerHTML='<option value="automodel"></option>'+state.models.map(m=>'<option value="'+esc(m)+'"></option>').join('');renderUsage();document.getElementById('usageDialog').showModal()}
function renderUsage(){const model=document.getElementById('usageModel').value.trim()||'automodel',format=document.getElementById('usageFormat').value;const env={ANTHROPIC_BASE_URL:location.origin,ANTHROPIC_API_KEY:'YOUR_API_KEY',ANTHROPIC_MODEL:model,ANTHROPIC_DEFAULT_OPUS_MODEL:model,ANTHROPIC_DEFAULT_SONNET_MODEL:model,ANTHROPIC_DEFAULT_HAIKU_MODEL:model};let text;if(format==='json'){env.ANTHROPIC_CUSTOM_HEADERS='x-opencode-session: SESSION_ID';text=JSON.stringify({env},null,2)}else if(format==='ps'){text=Object.entries(env).map(([k,v])=>'$env:'+k+" = '"+v.replace(/'/g,"''")+"'").join('\n')+'\nRemove-Item Env:ANTHROPIC_AUTH_TOKEN -ErrorAction SilentlyContinue\n$env:ANTHROPIC_CUSTOM_HEADERS = "x-opencode-session: $([guid]::NewGuid())"\nclaude'}else{const quote=v=>"'"+v.replace(/'/g,"'\\''")+"'";text=Object.entries(env).map(([k,v])=>'export '+k+'='+quote(v)).join('\n')+'\nunset ANTHROPIC_AUTH_TOKEN\nexport ANTHROPIC_CUSTOM_HEADERS="x-opencode-session: $(uuidgen)"\nclaude'}document.getElementById('usageConfig').textContent=text}
async function copyUsage(){const text=document.getElementById('usageConfig').textContent;try{if(navigator.clipboard&&window.isSecureContext){await navigator.clipboard.writeText(text)}else{const el=document.createElement('textarea');el.value=text;document.getElementById('usageDialog').appendChild(el);el.select();const ok=document.execCommand('copy');el.remove();if(!ok)throw Error('copy')}toast('已复制，请替换 YOUR_API_KEY')}catch(e){toast('复制失败，请选择配置文本手动复制')}}
let state={accounts:[],sessions:[]};const esc=s=>String(s).replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
async function api(path,opt){let r=await fetch('/admin/api/'+path,{headers:{'Content-Type':'application/json'},...opt});if(!r.ok)throw Error(await r.text());return r.status===204?null:r.json()}
function toast(s){let e=document.querySelector('#msg');e.textContent=s.trim();e.style.display='block';setTimeout(()=>e.style.display='none',3500)}
async function load(){state=await api('state');renderAccounts();renderSessions()}
function renderAccounts(){accounts.innerHTML=state.accounts.map(a=>"<tr style=\"opacity:"+(a.enabled?'1':'.55')+"\"><td><div class=\"account-name\"><input type=\"checkbox\" title=\"启用或禁用此账号\" "+(a.enabled?'checked':'')+" onchange=\"editAccount('"+a.id+"','','','',this.checked)\"><input type=\"text\" title=\"可直接修改账号名称\" value=\""+esc(a.name)+"\" onchange=\"editAccount('"+a.id+"',this.value,'','',null)\"></div></td><td>"+esc(a.masked_key)+"</td><td><select onchange=\"editAccount('"+a.id+"','','',this.value,null)\">"+state.models.map(m=>"<option value=\""+esc(m)+"\" "+(m===a.model?'selected':'')+">"+esc(m)+"</option>").join('')+"</select></td><td><button class=\"danger icon-button\" title=\"删除账号\" aria-label=\"删除账号\" onclick=\"delAccount('"+a.id+"')\">🗑️</button></td></tr>").join('')}
function renderSessions(){let q=filter.value.toLowerCase();sessions.innerHTML=state.sessions.filter(s=>s.session_id.toLowerCase().includes(q)).map(s=>"<tr><td><span class=\"session-preview\" tabindex=\"0\" data-preview=\"悬停加载最近对话\" onmouseenter=\"loadSessionPreview('"+s.hash+"',this)\" onfocus=\"loadSessionPreview('"+s.hash+"',this)\"><code>"+esc(s.session_id)+"</code></span></td><td>"+(s.last_seen?new Date(s.last_seen).toLocaleString():'—')+"</td><td><select onchange=\"moveSession('"+s.hash+"',this.value)\">"+state.accounts.map(a=>"<option value=\""+a.id+"\" "+(a.id===s.account_id?'selected':'')+">"+esc(a.name)+"</option>").join('')+"</select></td><td><select onchange=\"changeSessionModel('"+s.hash+"',this.value)\">"+(s.model?'':"<option value=\"\" selected disabled>等待下次通讯</option>")+state.models.map(m=>"<option value=\""+esc(m)+"\" "+(m===s.model?'selected':'')+">"+esc(m)+"</option>").join('')+"</select></td></tr>").join('')}
async function loadSessionPreview(hash,el){if(el.dataset.loaded)return;el.dataset.loaded='1';el.dataset.preview='正在加载…';try{let r=await api('sessions/'+hash+'/preview');el.dataset.preview=r.preview||'没有可预览的对话文本'}catch(e){el.dataset.preview='预览加载失败';el.dataset.loaded=''}}
async function addAccount(){try{await api('accounts',{method:'POST',body:JSON.stringify({APIKey:key.value})});key.value='';await load();toast('已添加，可在列表中修改名称')}catch(e){toast(e.message)}}
async function editAccount(id,n,k,model,enabled){try{let body={Name:n,APIKey:k,Model:model};if(enabled!==null)body.Enabled=enabled;await api('accounts/'+id,{method:'PATCH',body:JSON.stringify(body)});await load();toast('已保存；默认模型只影响新 session')}catch(e){toast(e.message);await load()}}
async function delAccount(id){let a=state.accounts.find(x=>x.id===id),count=state.sessions.filter(s=>s.account_id===id).length;if(count){alert('账号「'+a.name+'」仍绑定 '+count+' 个 session，不能删除。请先在会话列表中把它们改绑到其他账号。');return}if(!confirm('确认删除账号「'+a.name+'」？\n\n该 key 将从配置中永久移除，此操作不可撤销。'))return;try{await api('accounts/'+id,{method:'DELETE'});await load();toast('已删除')}catch(e){toast(e.message)}}
async function moveSession(hash,id){try{await api('sessions/'+hash,{method:'PATCH',body:JSON.stringify({account_id:id})});await load();toast('会话已改绑')}catch(e){toast(e.message);await load()}}
async function changeSessionModel(hash,model){try{await api('sessions/'+hash,{method:'PATCH',body:JSON.stringify({model:model})});await load();toast('会话模型已切换；下次请求立即生效')}catch(e){toast(e.message);await load()}}
load().catch(e=>toast(e.message));
</script></body></html>`))
