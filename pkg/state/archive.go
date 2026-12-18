package state

import (
	"crypto/rand"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func archiveFile(name string) bool {
	switch name {
	case "evidence.json", "REPORT.md", "report.json", "protected_hashes.json", "ast_signatures.json", "trajectory.jsonl":
		return true
	}
	return strings.HasPrefix(name, "prompt_") && strings.HasSuffix(name, ".md")
}

// Archive copies one task's runtime files before worktree cleanup. A new directory
// becomes visible in runs/ only after all files have been written. Old runs never
// participate in Load, resume, or merge checks.
func Archive(root, workDir, task string) (string, error) {
	if !filepath.IsLocal(task) || task == "." {
		return "", fmt.Errorf("invalid task path %q", task)
	}
	rel := filepath.Dir(EvidencePath(".", task))
	work, err := os.OpenRoot(workDir)
	if err != nil {
		return "", err
	}
	defer work.Close()
	src, err := work.OpenRoot(rel)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer src.Close()
	entries, err := fs.ReadDir(src.FS(), ".")
	if err != nil {
		return "", err
	}

	dst, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer dst.Close()
	runs := filepath.Join(rel, "runs")
	if err := dst.MkdirAll(runs, 0700); err != nil {
		return "", err
	}
	id := time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + rand.Text()[:10]
	temp := filepath.Join(runs, ".pending-"+id)
	final := filepath.Join(runs, id)
	if err := dst.Mkdir(temp, 0700); err != nil {
		return "", err
	}
	published := false
	defer func() {
		if !published {
			_ = dst.RemoveAll(temp)
		}
	}()
	for _, entry := range entries {
		name := entry.Name()
		if !archiveFile(name) {
			continue
		}
		if !entry.Type().IsRegular() {
			return "", fmt.Errorf("refusing non-regular evidence file %q", name)
		}
		data, err := src.ReadFile(name)
		if err != nil {
			return "", err
		}
		if err := dst.WriteFile(filepath.Join(temp, name), data, 0600); err != nil {
			return "", err
		}
	}
	if err := dst.Rename(temp, final); err != nil {
		return "", err
	}
	published = true
	return filepath.Join(root, final), nil
}

// LatestArchive returns the most recently published run, or an empty path.
func LatestArchive(root, task string) (string, error) {
	if !filepath.IsLocal(task) || task == "." {
		return "", fmt.Errorf("invalid task path %q", task)
	}
	runs := filepath.Join(filepath.Dir(EvidencePath(root, task)), "runs")
	entries, err := os.ReadDir(runs)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].IsDir() && !strings.HasPrefix(entries[i].Name(), ".") {
			return filepath.Join(runs, entries[i].Name()), nil
		}
	}
	return "", nil
}
