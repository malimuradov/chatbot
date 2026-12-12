// Package testutil locates repo-level fixtures for tests.
package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// RepoRoot walks up from the test working directory until docs/bundle-spec.md
// is found.
func RepoRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "docs", "bundle-spec.md")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("repository root not found from %s", dir)
		}
		dir = parent
	}
}

// Path resolves a repo-relative path and fails if it does not exist.
func Path(t testing.TB, rel string) string {
	t.Helper()
	full := filepath.Join(RepoRoot(t), filepath.FromSlash(rel))
	if _, err := os.Stat(full); err != nil {
		t.Fatalf("fixture %s missing (%v); run `make test-fixture`", rel, err)
	}
	return full
}

// Fixture returns the generated bundle path, with a clear message when the
// Python side has not produced it yet.
func Fixture(t testing.TB) string {
	t.Helper()
	if env := os.Getenv("REA_TEST_BUNDLE"); env != "" {
		if _, err := os.Stat(env); err != nil {
			t.Fatalf("REA_TEST_BUNDLE=%s missing: %v", env, err)
		}
		return env
	}
	return Path(t, "build/fixtures/roundtrip.reab")
}

// Expectation returns the JSON description that accompanies the fixture.
func Expectation(t testing.TB) string { return Path(t, "build/fixtures/roundtrip.json") }
