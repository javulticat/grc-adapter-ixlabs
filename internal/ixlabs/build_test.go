package ixlabs

import (
	"os"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

func TestDockerImageVersionMatchesPackageVersion(t *testing.T) {
	if !strings.HasPrefix(packageVersion, "v") {
		t.Fatalf("adapter version must start with v: %q", packageVersion)
	}
	dockerfile, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	want := `org.opencontainers.image.version="` + packageVersion + `"`
	if !strings.Contains(string(dockerfile), want) {
		t.Fatalf("Dockerfile must declare %s to match the adapter version", want)
	}
}

func TestBuildInfoRevisionRequiresKnownCleanSource(t *testing.T) {
	for _, test := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"missing", nil, ""},
		{"clean", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abcdef"}, {Key: "vcs.modified", Value: "false"}}}, "abcdef"},
		{"dirty", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abcdef"}, {Key: "vcs.modified", Value: "true"}}}, ""},
		{"unknown status", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abcdef"}}}, ""},
		{"invalid revision", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "secret\nvalue"}, {Key: "vcs.modified", Value: "false"}}}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := buildInfoRevision(test.info); got != test.want {
				t.Fatalf("revision=%q want %q", got, test.want)
			}
		})
	}
}

func TestBuildRevisionChangesImplementationWithoutRebindingAccount(t *testing.T) {
	original := buildRevision
	t.Cleanup(func() { buildRevision = original })
	env := testEnv()
	getenv := func(key string) string { return env[key] }
	sdkVersion, err := adapterSDKVersion()
	if err != nil {
		t.Fatal(err)
	}
	sdkSuffix := ".sdk." + sdkVersion
	buildRevision = "review-1" + sdkSuffix
	first, err := New(getenv, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	buildRevision = "review-2" + sdkSuffix
	second, err := New(getenv, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if first.description.Revision != packageVersion+"+review-1"+sdkSuffix || second.description.Revision != packageVersion+"+review-2"+sdkSuffix || first.description.AccountKey() != second.description.AccountKey() || first.description.Lifecycle != second.description.Lifecycle {
		t.Fatal("implementation revision did not change independently of account binding")
	}
	for _, invalid := range []string{"secret\nvalue", "secret value", strings.Repeat("x", 129), "source-without-sdk", "source.sdk.v0.0.0"} {
		buildRevision = invalid
		_, err := New(getenv, time.Second)
		if err == nil || strings.Contains(err.Error(), invalid) {
			t.Fatal("unsafe build metadata was accepted or included in an error")
		}
	}
	buildRevision = ""
	revision, err := adapterRevision()
	if err != nil || !strings.HasPrefix(revision, packageVersion+"+") || !strings.HasSuffix(revision, sdkSuffix) || len(revision) > 256 || strings.ContainsAny(revision, "\r\n\x00") {
		t.Fatalf("source build revision=%q err=%v", revision, err)
	}
	if again, err := adapterRevision(); err != nil || again != revision {
		t.Fatalf("cached source build revision=%q err=%v want=%q", again, err, revision)
	}
}
