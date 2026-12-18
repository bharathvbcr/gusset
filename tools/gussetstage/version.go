package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	gussetGoModule = "github.com/bharathvbcr/gusset"
	gussetCrate    = "gusset"
)

// checkVersionParity verifies that github.com/bharathvbcr/gusset in go.mod
// matches the gusset crate version in Cargo.lock.
func checkVersionParity(goModPath, cargoLockPath, archivePath string) error {
	var err error
	if goModPath == "" {
		goModPath, err = findGoMod()
		if err != nil {
			return err
		}
	}
	if cargoLockPath == "" {
		cargoLockPath, err = findCargoLock(archivePath)
		if err != nil {
			return err
		}
	}

	goVer, err := parseGoModVersion(goModPath, gussetGoModule)
	if err != nil {
		return err
	}
	cargoVer, err := parseCargoLockVersion(cargoLockPath, gussetCrate)
	if err != nil {
		return err
	}

	normGo := strings.TrimPrefix(goVer, "v")
	if normGo != cargoVer {
		return fmt.Errorf(
			"version mismatch: %s pins %s %s (%s), but %s pins %s %s; pin matching versions (vX.Y.Z in go.mod and X.Y.Z in Cargo.lock)",
			goModPath, gussetGoModule, goVer, normGo, cargoLockPath, gussetCrate, cargoVer,
		)
	}
	return nil
}

func findGoMod() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("cannot determine working directory to locate go.mod: %w", err)
	}
	if p := walkUpForFile(cwd, "go.mod"); p != "" {
		return p, nil
	}
	return "", fmt.Errorf("cannot find go.mod walking up from %s; pass -go-mod", cwd)
}

func findCargoLock(archivePath string) (string, error) {
	var roots []string
	if archivePath != "" {
		if abs, err := filepath.Abs(filepath.Dir(archivePath)); err == nil {
			roots = append(roots, abs)
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		roots = append(roots, cwd)
	}
	for _, root := range roots {
		if p := walkUpForFile(root, "Cargo.lock"); p != "" {
			return p, nil
		}
		if p := walkUpForFile(root, filepath.Join("rust", "Cargo.lock")); p != "" {
			return p, nil
		}
	}
	return "", fmt.Errorf("cannot find Cargo.lock near %s or working directory; pass -cargo-lock", archivePath)
}

func walkUpForFile(startDir, rel string) string {
	dir := startDir
	for {
		cand := filepath.Join(dir, rel)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// parseGoModVersion reads the required version of modulePath from go.mod.
func parseGoModVersion(path, modulePath string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %w", path, err)
	}

	var versions []string
	inRequireBlock := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := stripGoModComment(raw)
		if line == "" {
			continue
		}
		if inRequireBlock {
			if line == ")" {
				inRequireBlock = false
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && unquoteModToken(fields[0]) == modulePath {
				versions = append(versions, unquoteModToken(fields[1]))
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "require" {
			continue
		}
		if len(fields) >= 2 && fields[1] == "(" {
			inRequireBlock = true
			continue
		}
		if len(fields) >= 3 && unquoteModToken(fields[1]) == modulePath {
			versions = append(versions, unquoteModToken(fields[2]))
		}
	}

	switch len(versions) {
	case 0:
		return "", fmt.Errorf("%s does not require %s", path, modulePath)
	case 1:
		return versions[0], nil
	default:
		return "", fmt.Errorf("%s lists %d versions for %s (%s); expected exactly one", path, len(versions), modulePath, strings.Join(versions, ", "))
	}
}

func stripGoModComment(line string) string {
	if i := strings.Index(line, "//"); i >= 0 {
		line = line[:i]
	}
	return strings.TrimSpace(line)
}

func unquoteModToken(tok string) string {
	if len(tok) >= 2 && ((tok[0] == '"' && tok[len(tok)-1] == '"') || (tok[0] == '`' && tok[len(tok)-1] == '`')) {
		return tok[1 : len(tok)-1]
	}
	return tok
}

// parseCargoLockVersion reads the version of crateName from Cargo.lock.
func parseCargoLockVersion(path, crateName string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %w", path, err)
	}

	var versions []string
	inPackage := false
	var curName, curVersion string
	flush := func() {
		if inPackage && curName == crateName && curVersion != "" {
			versions = append(versions, curVersion)
		}
		curName = ""
		curVersion = ""
	}

	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "[[package]]" {
			flush()
			inPackage = true
			continue
		}
		if strings.HasPrefix(line, "[") {
			flush()
			inPackage = false
			continue
		}
		if !inPackage {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if i := strings.Index(v, "#"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		switch k {
		case "name":
			curName = v
		case "version":
			curVersion = v
		}
	}
	flush()

	switch len(versions) {
	case 0:
		return "", fmt.Errorf("%s has no [[package]] entry for %q", path, crateName)
	case 1:
		return versions[0], nil
	default:
		return "", fmt.Errorf("%s has %d [[package]] entries for %q (%s); expected exactly one", path, len(versions), crateName, strings.Join(versions, ", "))
	}
}
