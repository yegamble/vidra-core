package setup

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// bundledPostgresMajor is the PostgreSQL major the bundled compose database is
// allowed to run. A data directory is initialised by one major and the next
// major's image refuses to start on it ("upgrading the Docker image without
// upgrading the underlying database using pg_upgrade") — an existing install
// would take a database outage in the middle of its deploy. Changing this
// constant is therefore a deliberate act that must ship with a documented
// dump/restore or pg_upgrade procedure; it must never ride in on an automated
// image bump.
const bundledPostgresMajor = "18"

func TestBundledPostgresMajorIsPinned(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found walking up from the test directory")
		}
		dir = parent
	}
	raw, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	images := regexp.MustCompile(`(?m)^\s*image:\s*postgres:(\d+)\b`).FindAllSubmatch(raw, -1)
	if len(images) == 0 {
		t.Fatal("no postgres:<major> image found in docker-compose.yml")
	}
	for _, m := range images {
		if got := string(m[1]); got != bundledPostgresMajor {
			t.Errorf("docker-compose.yml runs postgres major %s, want %s: a major change needs a documented data-upgrade procedure and a deliberate edit of bundledPostgresMajor", got, bundledPostgresMajor)
		}
	}
}
