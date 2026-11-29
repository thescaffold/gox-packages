package tests

import (
	"testing"
	"testing/fstest"

	"github.com/thescaffold/gox-packages/libs/core/i18n"
	"github.com/thescaffold/gox-packages/libs/core/module"
)

// TranslationFS: YAML embedded in the host's binary is seeded into the media cache, so keys
// translate with no MediaBaseURL and nothing fetched.
func TestTranslationFS(t *testing.T) {
	i18n.ResetCache()
	fsys := fstest.MapFS{
		"translations/en/ntx/apps/seeded.yaml": {Data: []byte("post:\n  verify:\n    error:\n      expired: Link expired. Start again.\n")},
		"translations/README.md":               {Data: []byte("not yaml")},
	}
	m := module.New(module.CoreConfig{TranslationFS: fsys})
	var lang *i18n.Service
	for _, d := range m.Declarations() {
		if l, ok := d.(*i18n.Service); ok {
			lang = l
		}
	}
	if lang == nil {
		t.Fatal("no i18n.Service among the declarations")
	}
	if got := lang.Translate("apps.seeded.post.verify.error.expired", nil, nil); got != "Link expired. Start again." {
		t.Fatalf("translated %q", got)
	}
	// without it, the tail key, as before
	i18n.ResetCache()
	m = module.New(module.CoreConfig{})
	for _, d := range m.Declarations() {
		if l, ok := d.(*i18n.Service); ok {
			lang = l
		}
	}
	if got := lang.Translate("apps.seeded.post.verify.error.expired", nil, nil); got == "Link expired. Start again." {
		t.Fatalf("translated without the FS: %q", got)
	}
}
