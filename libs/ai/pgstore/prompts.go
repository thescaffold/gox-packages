package pgstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/thescaffold/gox-packages/libs/ai/core"
)

// Prompts reads and writes prompt templates and their versions. It implements
// core.PromptStore and core.PromptVersionStore.
type Prompts struct{ s *Store }

// Prompts returns the prompt template store.
func (s *Store) Prompts() Prompts { return Prompts{s} }

var (
	_ core.PromptStore        = Prompts{}
	_ core.PromptVersionStore = Prompts{}
)

// GetByKey returns the workspace's override of key if it has one, else the
// platform default (workspace ""), else core.ErrNotFound.
func (p Prompts) GetByKey(ctx context.Context, key, workspaceID string) (*core.PromptTemplate, error) {
	var t core.PromptTemplate
	err := p.s.DB.QueryRowContext(ctx, `
SELECT id, key, description, active_version_id, workspace_id FROM "AiPromptTemplates"
WHERE key = $1 AND workspace_id IN ($2, '')
ORDER BY (workspace_id = '') ASC LIMIT 1`, key, workspaceID).
		Scan(&t.ID, &t.Key, &t.Description, &t.ActiveVersionID, &t.WorkspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("prompt %q: %w", key, core.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// Get returns one version by id, or core.ErrNotFound.
func (p Prompts) Get(ctx context.Context, id string) (*core.PromptVersion, error) {
	return p.version(ctx, `WHERE v.id = $1`, id)
}

// GetActive returns the template's active version, or core.ErrNotFound when the
// template is unknown or has none.
func (p Prompts) GetActive(ctx context.Context, templateID string) (*core.PromptVersion, error) {
	return p.version(ctx, `JOIN "AiPromptTemplates" t ON t.active_version_id = v.id WHERE t.id = $1`, templateID)
}

func (p Prompts) version(ctx context.Context, where string, arg string) (*core.PromptVersion, error) {
	var v core.PromptVersion
	var vars []byte
	err := p.s.DB.QueryRowContext(ctx, `
SELECT v.id, v.template_id, v.version, v.body, v.variables, v.created_at
FROM "AiPromptVersions" v `+where, arg).
		Scan(&v.ID, &v.TemplateID, &v.Version, &v.Body, &vars, &v.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("prompt version %q: %w", arg, core.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(vars, &v.Variables); err != nil {
		return nil, err
	}
	return &v, nil
}

// ErrExists is returned when a template with the same key already exists for
// the workspace.
var ErrExists = errors.New("ai: prompt template already exists")

// CreateTemplate adds a template with no versions. An empty workspaceID makes
// the platform default; any other makes that workspace's override.
func (p Prompts) CreateTemplate(ctx context.Context, key, description, workspaceID string) (*core.PromptTemplate, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("%w: prompt key is empty", core.ErrValidation)
	}
	t := core.PromptTemplate{ID: p.s.newID(), Key: key, Description: description, WorkspaceID: workspaceID}
	res, err := p.s.DB.ExecContext(ctx, `
INSERT INTO "AiPromptTemplates" (id, key, description, workspace_id, created_at)
VALUES ($1, $2, $3, $4, $5) ON CONFLICT (key, workspace_id) DO NOTHING`,
		t.ID, t.Key, t.Description, t.WorkspaceID, p.s.now().UTC())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("prompt %q: %w", key, ErrExists)
	}
	return &t, nil
}

// AddVersion appends the next version of a template. Versions are immutable:
// to change a prompt, add a version and Activate it. It does not activate.
func (p Prompts) AddVersion(ctx context.Context, templateID, body string, variables []string) (*core.PromptVersion, error) {
	if variables == nil {
		variables = []string{}
	}
	vars, err := json.Marshal(variables)
	if err != nil {
		return nil, err
	}
	tx, err := p.s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Lock the template so two writers cannot take the same version number.
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM "AiPromptTemplates" WHERE id = $1 FOR UPDATE`, templateID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("prompt template %q: %w", templateID, core.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	v := core.PromptVersion{ID: p.s.newID(), TemplateID: templateID, Body: body,
		Variables: append([]string(nil), variables...), CreatedAt: p.s.now().UTC().Truncate(time.Microsecond)}
	err = tx.QueryRowContext(ctx, `
INSERT INTO "AiPromptVersions" (id, template_id, version, body, variables, created_at)
SELECT $1, $2, COALESCE(MAX(version), 0) + 1, $3, $4::jsonb, $5 FROM "AiPromptVersions" WHERE template_id = $2
RETURNING version`, v.ID, templateID, body, string(vars), v.CreatedAt).Scan(&v.Version)
	if err != nil {
		return nil, err
	}
	return &v, tx.Commit()
}

// Activate makes versionID the template's live version. It returns
// core.ErrNotFound unless the version belongs to the template.
func (p Prompts) Activate(ctx context.Context, templateID, versionID string) error {
	res, err := p.s.DB.ExecContext(ctx, `
UPDATE "AiPromptTemplates" SET active_version_id = $2
WHERE id = $1 AND EXISTS (SELECT 1 FROM "AiPromptVersions" WHERE id = $2 AND template_id = $1)`,
		templateID, versionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("prompt version %q of %q: %w", versionID, templateID, core.ErrNotFound)
	}
	return nil
}

// Versions lists a template's versions, oldest first.
func (p Prompts) Versions(ctx context.Context, templateID string) ([]core.PromptVersion, error) {
	rows, err := p.s.DB.QueryContext(ctx, `
SELECT id, template_id, version, body, variables, created_at FROM "AiPromptVersions"
WHERE template_id = $1 ORDER BY version`, templateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.PromptVersion
	for rows.Next() {
		var v core.PromptVersion
		var vars []byte
		if err := rows.Scan(&v.ID, &v.TemplateID, &v.Version, &v.Body, &vars, &v.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(vars, &v.Variables); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
