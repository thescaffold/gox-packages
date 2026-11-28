package crud

import (
	"strings"
	"testing"
)

type keyProbe struct{}

// Two modules' "file (file.File)" resources shared one registry entry, so an
// unscoped one could hide behind a scoped one hydrated after it.
func TestResourceKeyNamesThePackage(t *testing.T) {
	k := resourceKey[keyProbe]("file")
	if !strings.Contains(k, "gox-packages/libs/core/crud.keyProbe") || !strings.HasPrefix(k, "file (") {
		t.Fatalf("key = %q", k)
	}
}
