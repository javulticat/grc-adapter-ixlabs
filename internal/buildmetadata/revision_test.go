package buildmetadata

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

func TestRevisionHashesOnlyAllowlistedBuildInputs(t *testing.T) {
	root, write := revisionFixture(t)
	current := func() string {
		t.Helper()
		value, err := Revision(root)
		if err != nil || !strings.HasPrefix(value, "sha256.") || !strings.HasSuffix(value, ".sdk.v0.1.1") || len(value) != 82 {
			t.Fatalf("revision=%q err=%v", value, err)
		}
		return value
	}
	first := current()
	for _, path := range []string{".env", "reference/archive.zip", "coverage.out", ".git/config", "internal/runtime_test.go", "go.work", "go.work.sum", "README.md"} {
		write(path, "excluded secret or non-build input")
	}
	if current() != first {
		t.Fatal("revision changed for excluded inputs or repeated computation")
	}
	write("internal/runtime.go", "package changed\n")
	second := current()
	if second == first {
		t.Fatal("adapter source was omitted from the revision")
	}
	write("go.sum", "updated dependency checksum\n")
	if current() == second {
		t.Fatal("dependency checksums were omitted from the revision")
	}
	third := current()
	write("go.mod", "module fixture\nrequire "+SDKModulePath+" v0.2.0\n")
	updated, err := Revision(root)
	if err != nil || !strings.HasSuffix(updated, ".sdk.v0.2.0") || strings.Split(updated, ".sdk.")[0] == strings.Split(third, ".sdk.")[0] {
		t.Fatalf("SDK requirement did not change source identity and version: revision=%q err=%v", updated, err)
	}
	if err := os.Remove(filepath.Join(root, "go.sum")); err != nil {
		t.Fatal(err)
	}
	if _, err := Revision(root); err == nil {
		t.Fatal("missing build input was ignored")
	}
}

func TestRevisionRequiresVersionedSDKAndRegularInputs(t *testing.T) {
	for name, data := range map[string]string{
		"invalid module": "not a go.mod file\n",
		"missing SDK":    "module fixture\n",
		"replacement":    "module fixture\nrequire " + SDKModulePath + " v0.1.1\nreplace " + SDKModulePath + " => ../controller\n",
	} {
		t.Run(name, func(t *testing.T) {
			root, write := revisionFixture(t)
			write("go.mod", data)
			if _, err := Revision(root); err == nil {
				t.Fatal("invalid SDK module identity was accepted")
			}
		})
	}
	t.Run("symlink", func(t *testing.T) {
		root, _ := revisionFixture(t)
		if err := os.Symlink("runtime.go", filepath.Join(root, "internal", "linked.go")); err != nil {
			t.Fatal(err)
		}
		if _, err := Revision(root); err == nil {
			t.Fatal("symlinked source input was accepted")
		}
	})
}

func TestFormatRevisionValidatesBoundedSourceAndSDK(t *testing.T) {
	value, err := FormatRevision("source-1", "v0.1.1")
	if err != nil || value != "source-1.sdk.v0.1.1" {
		t.Fatalf("revision=%q err=%v", value, err)
	}
	for _, source := range []string{"", "unsafe\nvalue", "unsafe value", strings.Repeat("x", 129), strings.Repeat("x", 120)} {
		if _, err := FormatRevision(source, "v0.1.1"); err == nil {
			t.Fatal("invalid or excessive source identity was accepted")
		}
	}
	for _, version := range []string{"", "devel", "v2.0.0", "secret\nvalue"} {
		if _, err := FormatRevision("source-1", version); err == nil {
			t.Fatal("invalid SDK version was accepted")
		}
	}
}

func TestSDKVersionRequiresUnreplacedModuleBuildInfo(t *testing.T) {
	info := func(version string, replacement *debug.Module) *debug.BuildInfo {
		return &debug.BuildInfo{Deps: []*debug.Module{{Path: SDKModulePath, Version: version, Replace: replacement}}}
	}
	for _, test := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"missing build info", nil, ""},
		{"missing SDK", &debug.BuildInfo{}, ""},
		{"published SDK", info("v0.1.1", nil), "v0.1.1"},
		{"unversioned SDK", info("(devel)", nil), ""},
		{"replaced SDK", info("v0.1.1", &debug.Module{Path: "../controller"}), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := SDKVersion(test.info)
			if got != test.want || (err == nil) != (test.want != "") {
				t.Fatalf("SDK version=%q err=%v want=%q", got, err, test.want)
			}
		})
	}
}

func revisionFixture(t *testing.T) (string, func(string, string)) {
	t.Helper()
	root := t.TempDir()
	write := func(path, data string) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module fixture\nrequire "+SDKModulePath+" v0.1.1\n")
	write("go.sum", "")
	write("cmd/main.go", "package main\n")
	write("internal/runtime.go", "package runtime\n")
	return root, write
}
