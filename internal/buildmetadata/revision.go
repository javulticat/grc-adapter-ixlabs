package buildmetadata

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

const SDKModulePath = "github.com/javulticat/gitlab-runner-controller"

var identifier = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func ValidRevision(value string) bool {
	return identifier.MatchString(value)
}

func FormatRevision(source, sdkVersion string) (string, error) {
	if !ValidRevision(source) || !validSDKVersion(sdkVersion) {
		return "", errors.New("adapter source and SDK version must be bounded revision identifiers")
	}
	value := source + ".sdk." + sdkVersion
	if !ValidRevision(value) {
		return "", errors.New("combined adapter and SDK revision exceeds 128 characters")
	}
	return value, nil
}

func SDKVersion(info *debug.BuildInfo) (string, error) {
	if info != nil {
		for _, dependency := range info.Deps {
			if dependency.Path == SDKModulePath {
				if dependency.Replace != nil || !validSDKVersion(dependency.Version) {
					return "", errors.New("adapter SDK must use a versioned module without replacements")
				}
				return dependency.Version, nil
			}
		}
	}
	return "", errors.New("adapter SDK version is missing from build metadata")
}

// Revision identifies adapter source and the published controller SDK requirement.
func Revision(adapterRoot string) (string, error) {
	moduleData, err := os.ReadFile(filepath.Join(adapterRoot, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read adapter module: %w", err)
	}
	file, err := modfile.Parse("go.mod", moduleData, nil)
	if err != nil {
		return "", fmt.Errorf("parse adapter module: %w", err)
	}
	for _, replacement := range file.Replace {
		if replacement.Old.Path == SDKModulePath {
			return "", errors.New("adapter SDK must use a versioned module without replacements")
		}
	}
	sdkVersion := ""
	for _, requirement := range file.Require {
		if requirement.Mod.Path == SDKModulePath {
			sdkVersion = requirement.Mod.Version
			break
		}
	}
	if !validSDKVersion(sdkVersion) {
		return "", errors.New("adapter module must require a valid controller SDK version")
	}
	digest := sha256.New()
	if _, err := fmt.Fprintf(digest, "grc-adapter-ixlabs-source-v2\x00%s\x00", sdkVersion); err != nil {
		return "", fmt.Errorf("hash build revision: %w", err)
	}
	files := []string{"go.mod", "go.sum"}
	for _, dir := range []string{"cmd", "internal"} {
		if err := fs.WalkDir(os.DirFS(adapterRoot), dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
				files = append(files, path)
			}
			return nil
		}); err != nil {
			return "", fmt.Errorf("read adapter build input paths: %w", err)
		}
	}
	slices.Sort(files)
	if len(files) > 4096 {
		return "", errors.New("adapter build inputs exceed 4096 files")
	}
	for _, path := range files {
		if err := hashFile(digest, path, filepath.Join(adapterRoot, path)); err != nil {
			return "", err
		}
	}
	return FormatRevision("sha256."+hex.EncodeToString(digest.Sum(nil)), sdkVersion)
}

func validSDKVersion(version string) bool {
	return ValidRevision(version) && module.Check(SDKModulePath, version) == nil
}

func hashFile(digest io.Writer, name, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect build input %s: %w", name, err)
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return fmt.Errorf("build input %s must be a regular file no larger than 4 MiB", name)
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open build input %s: %w", name, err)
	}
	defer file.Close()
	if _, err := fmt.Fprintf(digest, "%s\x00%d\x00", name, info.Size()); err != nil {
		return fmt.Errorf("hash build input name %s: %w", name, err)
	}
	if _, err := io.Copy(digest, io.LimitReader(file, (4<<20)+1)); err != nil {
		return fmt.Errorf("hash build input %s: %w", name, err)
	}
	return nil
}
