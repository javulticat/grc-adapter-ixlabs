package ixlabs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/javulticat/grc-adapter-ixlabs/internal/buildmetadata"
)

const packageVersion = "v0.1.3"

var buildRevision string

var adapterSDKVersion = sync.OnceValues(func() (string, error) {
	info, _ := debug.ReadBuildInfo()
	return buildmetadata.SDKVersion(info)
})

var executableRevision = sync.OnceValues(func() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return "sha256." + hex.EncodeToString(digest.Sum(nil)), nil
})

var fallbackBuildRevision = sync.OnceValues(func() (string, error) {
	info, _ := debug.ReadBuildInfo()
	revision := buildInfoRevision(info)
	if revision == "" {
		var err error
		revision, err = executableRevision()
		if err != nil {
			return "", errors.New("could not determine adapter build revision")
		}
	}
	sdkVersion, err := adapterSDKVersion()
	if err != nil {
		return "", err
	}
	return buildmetadata.FormatRevision(revision, sdkVersion)
})

func buildInfoRevision(info *debug.BuildInfo) string {
	if info == nil {
		return ""
	}
	revision, clean := "", false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			clean = setting.Value == "false"
		}
	}
	if !clean || !buildmetadata.ValidRevision(revision) {
		return ""
	}
	return revision
}

func adapterRevision() (string, error) {
	sdkVersion, err := adapterSDKVersion()
	if err != nil {
		return "", errors.New("could not determine adapter SDK version")
	}
	revision := buildRevision
	if revision != "" && (!buildmetadata.ValidRevision(revision) || !strings.HasSuffix(revision, ".sdk."+sdkVersion)) {
		return "", errors.New("invalid adapter build revision")
	}
	if revision == "" {
		revision, err = fallbackBuildRevision()
		if err != nil {
			return "", errors.New("could not determine adapter build revision")
		}
	}
	return packageVersion + "+" + revision, nil
}
