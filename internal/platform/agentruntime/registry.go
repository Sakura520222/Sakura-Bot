// Package agentruntime runs explicitly requested, tenant-scoped business tasks.
package agentruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

var (
	ErrInput       = errors.New("invalid agent input")
	ErrDenied      = errors.New("agent access denied")
	ErrMissing     = errors.New("agent resource not found")
	ErrConflict    = errors.New("agent state changed")
	ErrUnavailable = errors.New("agent runtime unavailable")
)
var validID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var requestKey = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,96}$`)

type tool struct {
	name, description string
	risk              int
	schema            json.RawMessage
	parse             func(json.RawMessage) (json.RawMessage, error)
	apply             func(context.Context, *Store, *database.TenantTx, Run, json.RawMessage) (any, error)
}

func register[T any](name string, risk int, desc, props string, normalize func(*T) bool, action func(context.Context, *Store, *database.TenantTx, Run, T) (any, error)) tool {
	decode := func(raw json.RawMessage) (T, error) {
		var args T
		if len(raw) > 16<<10 || len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' {
			return args, ErrInput
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if d.Decode(&args) != nil || d.Decode(new(any)) != io.EOF || !normalize(&args) {
			return args, ErrInput
		}
		return args, nil
	}
	return tool{name: name, risk: risk, description: desc, schema: json.RawMessage(props),
		parse: func(raw json.RawMessage) (json.RawMessage, error) {
			args, err := decode(raw)
			if err != nil {
				return nil, err
			}
			return json.Marshal(args)
		},
		apply: func(ctx context.Context, s *Store, tx *database.TenantTx, r Run, raw json.RawMessage) (any, error) {
			args, err := decode(raw)
			if err != nil {
				return nil, err
			}
			return action(ctx, s, tx, r, args)
		}}
}

type noArgs struct{}
type listArgs struct {
	Limit int `json:"limit"`
}
type draftArgs struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}
type tagArgs struct {
	Label string `json:"label"`
}
type deleteArgs struct {
	ID string `json:"draft_id"`
}

func cleanTag(v string) string { return strings.ToLower(strings.TrimSpace(v)) }
func validTag(v string) bool {
	return v != "" && utf8.RuneCountInString(v) <= 64 && strings.IndexFunc(v, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '_' || r == '-')
	}) < 0
}

var tools = []tool{
	register("inspect_asset", 0, "Read the bound chat's title, type, and labels.",
		`{"type":"object","properties":{},"required":[],"additionalProperties":false}`, func(*noArgs) bool { return true }, inspectAsset),
	register("list_drafts", 0, "List existing draft IDs and titles on this asset, newest first.",
		`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":10}},"required":["limit"],"additionalProperties":false}`,
		func(a *listArgs) bool { return a.Limit >= 1 && a.Limit <= 10 }, listDrafts),
	register("create_draft", 1, "Save a new unpublished draft for this asset.",
		`{"type":"object","properties":{"title":{"type":"string","minLength":1,"maxLength":120},"body":{"type":"string","minLength":1,"maxLength":8000}},"required":["title","body"],"additionalProperties":false}`,
		func(a *draftArgs) bool {
			a.Title = strings.TrimSpace(a.Title)
			a.Body = strings.TrimSpace(a.Body)
			return a.Title != "" && a.Body != "" && utf8.RuneCountInString(a.Title) <= 120 && utf8.RuneCountInString(a.Body) <= 8000
		}, createDraft),
	register("add_tag", 2, "Add one explicitly authorized community label to this asset.",
		`{"type":"object","properties":{"label":{"type":"string","minLength":1,"maxLength":64}},"required":["label"],"additionalProperties":false}`,
		func(a *tagArgs) bool { a.Label = cleanTag(a.Label); return validTag(a.Label) }, addTag),
	register("delete_draft", 3, "Delete a specific existing draft on this asset. Always requires an authenticated human approval.",
		`{"type":"object","properties":{"draft_id":{"type":"string","pattern":"^[0-9a-f]{32}$"}},"required":["draft_id"],"additionalProperties":false}`,
		func(a *deleteArgs) bool { return validID.MatchString(a.ID) }, deleteDraft),
}

func lookupTool(name string) *tool {
	for i := range tools {
		if tools[i].name == name {
			return &tools[i]
		}
	}
	return nil
}
func toolSchema() json.RawMessage {
	type function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	type entry struct {
		Type     string   `json:"type"`
		Function function `json:"function"`
	}
	list := make([]entry, 0, len(tools))
	for _, v := range tools {
		list = append(list, entry{"function", function{v.name, v.description, v.schema}})
	}
	raw, err := json.Marshal(list)
	if err != nil {
		panic(err)
	}
	return raw
}
func signature(t *tool, args json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(t.name))
	h.Write([]byte{0})
	h.Write(args)
	return hex.EncodeToString(h.Sum(nil))
}

func inspectAsset(ctx context.Context, s *Store, tx *database.TenantTx, r Run, _ noArgs) (any, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT title,chat_type FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND enabled=TRUE`, r.TenantID, r.CommunityID, r.AssetID)
	if err != nil {
		return nil, err
	}
	var title, kind string
	if err = row.Scan(&title, &kind); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT label FROM workflow_asset_tags WHERE tenant_id=? AND asset_id=? ORDER BY label LIMIT 100`, r.TenantID, r.AssetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	labels := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		labels = append(labels, v)
	}
	return map[string]any{"title": title, "type": kind, "labels": labels}, rows.Err()
}
func listDrafts(ctx context.Context, s *Store, tx *database.TenantTx, r Run, a listArgs) (any, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,title FROM agent_drafts WHERE tenant_id=? AND community_id=? AND asset_id=? ORDER BY created_at DESC,id DESC LIMIT ?`, r.TenantID, r.CommunityID, r.AssetID, a.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []map[string]string{}
	for rows.Next() {
		var id, title string
		if err := rows.Scan(&id, &title); err != nil {
			return nil, err
		}
		result = append(result, map[string]string{"id": id, "title": title})
	}
	return result, rows.Err()
}
func createDraft(ctx context.Context, s *Store, tx *database.TenantTx, r Run, a draftArgs) (any, error) {
	id := database.NewUUIDv7Hex()
	_, err := tx.ExecContext(ctx, `INSERT INTO agent_drafts(id,tenant_id,community_id,asset_id,run_id,step_no,title,body,created_at) VALUES(?,?,?,?,?,?,?,?,?)`, id, r.TenantID, r.CommunityID, r.AssetID, r.ID, r.Step, a.Title, a.Body, s.now().UnixMilli())
	return map[string]string{"draft_id": id, "title": a.Title}, err
}
func addTag(ctx context.Context, s *Store, tx *database.TenantTx, r Run, a tagArgs) (any, error) {
	conflict := " ON DUPLICATE KEY UPDATE label=label"
	if s.dialect == database.DialectSQLite {
		conflict = " ON CONFLICT(tenant_id,asset_id,label) DO NOTHING"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO workflow_asset_tags(tenant_id,asset_id,label) VALUES(?,?,?)`+conflict, r.TenantID, r.AssetID, a.Label)
	return map[string]string{"label": a.Label}, err
}
func deleteDraft(ctx context.Context, s *Store, tx *database.TenantTx, r Run, a deleteArgs) (any, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM agent_drafts WHERE tenant_id=? AND community_id=? AND asset_id=? AND id=?`, r.TenantID, r.CommunityID, r.AssetID, a.ID)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return nil, ErrMissing
	}
	return map[string]string{"deleted": a.ID}, err
}
