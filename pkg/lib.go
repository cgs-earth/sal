package pkg

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var ErrSalDirNotFound = errors.New("sal directory not found. Have you initialized your project with `sal init`?")
var ErrCantMakeSalDirInHome = errors.New("a sal project directory should not be the home directory; ~/.sal is intended for user-wide configuration")

// DefaultGitRemote returns the default git remote repository URL.
// It prefers origin, then falls back to the first configured remote.
func DefaultGitRemote() (string, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", fmt.Errorf("git is not installed or not on PATH: %w", err)
	}

	out, err := exec.Command("git", "remote", "get-url", "origin").Output()
	if err == nil {
		remote := strings.TrimSpace(string(out))
		if remote != "" {
			return normalizeGitRemote(remote)
		}
	}

	out, err = exec.Command("git", "remote").Output()
	if err != nil {
		return "", fmt.Errorf("failed to list git remotes: %w", err)
	}

	remotes := strings.Fields(string(out))
	if len(remotes) == 0 {
		return "", fmt.Errorf("git repository has no remotes configured")
	}

	out, err = exec.Command("git", "remote", "get-url", remotes[0]).Output()
	if err != nil {
		return "", fmt.Errorf("failed to get git remote %q URL: %w", remotes[0], err)
	}

	remoteURL := strings.TrimSpace(string(out))
	if remoteURL == "" {
		return "", fmt.Errorf("git remote %q has empty URL", remotes[0])
	}

	return normalizeGitRemote(remoteURL)
}

// scpLikeRemote matches git's scp-like ssh remote syntax, e.g.
// git@github.com:bob/foo.git.
var scpLikeRemote = regexp.MustCompile(`^[A-Za-z0-9._~-]+@([A-Za-z0-9._-]+):(.+)$`)

// sshRemoteWarning keeps the ssh remote warning from repeating every time a
// command re-reads the remote, which build does several times per run.
var sshRemoteWarning sync.Once

// normalizeGitRemote maps an ssh git remote to the https URL serving the same
// repository, so that everything SAL derives from the remote, above all the
// base URL that project-relative terms resolve against, stays an absolute
// http(s) IRI. An ssh remote that cannot be mapped is an error; anything that
// is not an ssh remote is returned unchanged.
func normalizeGitRemote(remote string) (string, error) {
	var host, path string
	switch {
	case strings.HasPrefix(remote, "ssh://"):
		u, err := url.Parse(remote)
		if err != nil || u.Hostname() == "" || strings.Trim(u.Path, "/") == "" {
			return "", fmt.Errorf("git remote %q is an ssh remote that cannot be mapped to an https URL; set an http(s) remote instead", remote)
		}
		host, path = u.Hostname(), strings.Trim(u.Path, "/")
	case scpLikeRemote.MatchString(remote):
		m := scpLikeRemote.FindStringSubmatch(remote)
		host, path = m[1], strings.Trim(m[2], "/")
		if path == "" {
			return "", fmt.Errorf("git remote %q is an ssh remote that cannot be mapped to an https URL; set an http(s) remote instead", remote)
		}
	default:
		return remote, nil
	}

	mapped := "https://" + host + "/" + path
	sshRemoteWarning.Do(func() {
		slog.Warn(fmt.Sprintf("git remote %s is an ssh remote; heuristically mapping it to %s for the project base URL", remote, mapped))
	})
	return mapped, nil
}

func DefaultSalBase() (string, error) {
	remote, err := DefaultGitRemote()
	if err != nil {
		return "", err
	}
	remote = strings.TrimSuffix(remote, ".git")
	if !strings.HasSuffix(remote, "/") {
		remote += "/"
	}
	return remote, nil
}

func GitProjectName() (string, error) {
	remote, err := DefaultGitRemote()
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(filepath.Base(remote), ".git"), nil
}

// GitProjectOwner returns the owner of the git repository according to the url
func GitProjectOwner() (string, error) {
	remote, err := DefaultGitRemote()
	if err != nil {
		return "", err
	}
	remote = strings.TrimSuffix(remote, ".git")
	parts := strings.Split(remote, "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("unexpected git remote format: %s", remote)
	}
	return parts[len(parts)-2], nil
}

// GitProjectOwnerIRI returns the IRI of the account or organization owning the
// git repository, the project base without its last path segment, so that
// https://github.com/cgs-earth/sal/ is owned by https://github.com/cgs-earth.
func GitProjectOwnerIRI() (string, error) {
	base, err := DefaultSalBase()
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(strings.TrimSuffix(base, "/"))
	if err != nil {
		return "", err
	}
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if parsed.Host == "" || len(segments) < 2 {
		return "", fmt.Errorf("git remote %s does not name a repository under an owner", base)
	}
	parsed.Path = "/" + strings.Join(segments[:len(segments)-1], "/")
	return parsed.String(), nil
}

// SALProjectDir walks up from the current directory to find the nearest
// project-local .sal directory without crossing the user's home directory.
func SALProjectDir(getHomeDir func() (string, error)) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}

	home, err := getHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to determine user home directory: %w", err)
	}
	cwd, err = canonicalPath(cwd)
	if err != nil {
		return "", fmt.Errorf("failed to resolve current directory: %w", err)
	}
	home, err = canonicalPath(home)
	if err != nil {
		return "", fmt.Errorf("failed to resolve home directory: %w", err)
	}

	if cwd == home {
		return "", ErrCantMakeSalDirInHome
	}

	for {
		// if we have recursed up to the home directory, the error should be generic
		// since a sal dir wasn't found in general and we don't want to suggest
		// anything about the home dir walk that was an internal implementation detail
		if cwd == home {
			return "", ErrSalDirNotFound
		}

		salDir := filepath.Join(cwd, ".sal")
		if info, err := os.Stat(salDir); err == nil && info.IsDir() {
			return cwd, nil
		}

		parent := filepath.Dir(cwd)
		if parent == cwd {
			break
		}

		cwd = parent
	}

	return "", ErrSalDirNotFound
}

func SalDataDir() (string, error) {
	salDir, err := SALProjectDir(os.UserHomeDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(salDir, ".sal", "data"), nil
}

// SalImportsDir returns the directory the OCI artifacts a project imports are
// pulled into. It sits under .sal/data because its contents are pulled rather
// than authored, but it is not part of the built data product.
func SalImportsDir() (string, error) {
	dataDir, err := SalDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, "imports"), nil
}

// SalBlobsDir returns the directory the vocabulary and imported ontology
// documents a project pins are stored under, named by the SHA-256 or git
// commit hash version.PinnedVocabularies pins them at. It sits under
// .sal/data because its contents are cached rather than authored, but it is
// not part of the built data product.
func SalBlobsDir() (string, error) {
	dataDir, err := SalDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, "blobs"), nil
}

// SalStacDir returns the directory `sal build` writes the STAC catalog
// describing the data product into. It sits under .sal/data rather than
// beside .sal/config.jsonld because it is regenerated on every build and names
// the table's current metadata file and snapshot, which would leave a
// git-tracked file dirty after each build.
func SalStacDir() (string, error) {
	dataDir, err := SalDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, "stac"), nil
}

// Return the path to the build iceberg data product in the .sal/data directory
func SalBuiltDataProductPath() (string, error) {
	salDataDir, err := SalDataDir()
	if err != nil {
		return "", err
	}

	projectName, err := GitProjectName()
	if err != nil {
		return "", err
	}
	return filepath.Join(salDataDir, projectName), nil
}

func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// GitUserName returns the user.name git is configured with, or an empty string
// when none is set.
func GitUserName() (string, error) {
	out, err := exec.Command("git", "config", "user.name").Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get git user.name: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func GitCommitHash() (string, error) {
	out, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("failed to get git commit hash: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// GitCommitMessage returns the full message of the commit HEAD is at, which
// a build records on its snapshot when it is given no --message of its own.
// A repository with no commit yet is an error.
func GitCommitMessage() (string, error) {
	out, err := exec.Command("git", "log", "-1", "--pretty=%B").Output()
	if err != nil {
		return "", fmt.Errorf("failed to get the message of the git commit HEAD is at: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// UncommittedChangesInGit returns true if the current git worktree contains
// uncommitted changes
func UncommittedChangesInGit() (bool, error) {
	out, err := exec.Command("git", "status", "-s").Output()
	if err != nil {
		return false, fmt.Errorf("failed to get git status: %w", err)
	}
	if len(out) != 0 {
		return true, nil
	}

	return false, nil
}

// BytesToHumanReadable returns a human-readable size using MB for
// larger uploads and KB for smaller sizes
func BytesToHumanReadable(bytes int64) string {
	if bytes >= 1024*1024 {
		return fmt.Sprintf("%.2f MB", float64(bytes)/(1024*1024))
	}
	return fmt.Sprintf("%.2f KB", float64(bytes)/1024)
}

func GetLatestCommitMsg() (string, error) {
	out, err := exec.Command("git", "log", "-1", "--pretty=%B").Output()
	if err != nil {
		return "", fmt.Errorf("failed to get latest git commit message: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
