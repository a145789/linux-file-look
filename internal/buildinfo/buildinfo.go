// Package buildinfo exposes compile-time release metadata and repository links.
// It uses only the Go standard library so non-UI packages can depend on it.
package buildinfo

import (
	"runtime/debug"
	"strings"
)

// Commit and BuildDate may be set at link time via -ldflags -X (or MYGO_LDFLAGS).
var (
	Commit    string
	BuildDate string
)

const (
	// RepoSlug is the canonical GitHub repository slug.
	RepoSlug = "a145789/linux-file-look"
	// RepoURL is the project home page on GitHub.
	RepoURL = "https://github.com/a145789/linux-file-look"
	// ReleasesURL is the GitHub Releases page.
	ReleasesURL = "https://github.com/a145789/linux-file-look/releases"
	// ChangelogURL points to the repository changelog.
	ChangelogURL = "https://github.com/a145789/linux-file-look/blob/main/CHANGELOG.md"
	// IssuesURL points to the GitHub issue tracker.
	IssuesURL = "https://github.com/a145789/linux-file-look/issues"
)

// Metadata describes the running build.
type Metadata struct {
	Version      string
	Commit       string
	BuildDate    string
	RepoURL      string
	ReleasesURL  string
	ChangelogURL string
	IssuesURL    string
}

// Resolve builds Metadata from the application version, link-time variables,
// and VCS metadata embedded by the Go toolchain as a fallback.
func Resolve(appVersion string) Metadata {
	ver := strings.TrimPrefix(strings.TrimSpace(appVersion), "v")
	if ver == "" {
		ver = "dev"
	}
	commit := strings.TrimSpace(Commit)
	buildDate := strings.TrimSpace(BuildDate)
	if commit == "" || buildDate == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					if commit == "" && s.Value != "" {
						commit = s.Value
					}
				case "vcs.time":
					if buildDate == "" && s.Value != "" {
						buildDate = s.Value
					}
				}
			}
		}
	}
	if len(commit) > 7 {
		commit = commit[:7]
	}
	return Metadata{
		Version:      ver,
		Commit:       commit,
		BuildDate:    buildDate,
		RepoURL:      RepoURL,
		ReleasesURL:  ReleasesURL,
		ChangelogURL: ChangelogURL,
		IssuesURL:    IssuesURL,
	}
}

// DisplayVersion returns the formatted version label (e.g. "v0.1.0" or "dev").
func (m Metadata) DisplayVersion() string {
	ver := strings.TrimPrefix(strings.TrimSpace(m.Version), "v")
	if ver == "" || ver == "dev" {
		return "dev"
	}
	return "v" + ver
}

// DetailLabel returns the version with the short commit hash when available.
func (m Metadata) DetailLabel() string {
	dv := m.DisplayVersion()
	if c := strings.TrimSpace(m.Commit); c != "" {
		return dv + " (" + c + ")"
	}
	return dv
}
