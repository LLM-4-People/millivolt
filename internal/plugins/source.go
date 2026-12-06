package plugins

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	millivolt "github.com/LLM-4-People/millivolt"
)

// GitHub source bounds. These are internal guardrails: the installer fetches
// only allowlisted HTTPS hosts, under one timeout, one redirect budget and
// two byte caps (the release document and the archive itself).
const (
	sourceTimeout        = 30 * time.Second
	sourceMaxRedirects   = 5
	sourceMaxReleaseJSON = 256 << 10

	// sourceSchemeGitHub is the one spelling of the GitHub source scheme
	// prefix every accepted form composes from or recognizes (R7-C18).
	sourceSchemeGitHub = "github:"
)

var (
	allowedSourceHosts = map[string]bool{
		"api.github.com":                       true,
		"github.com":                           true,
		"objects.githubusercontent.com":        true,
		"release-assets.githubusercontent.com": true,
	}
	sourceAssetCDNHosts = map[string]bool{
		"objects.githubusercontent.com":        true,
		"release-assets.githubusercontent.com": true,
	}
	githubNamePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)
	pluginAssetPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}` + regexp.QuoteMeta(PackageArchiveSuffix) + `$`)
)

// FetchedPlugin is one downloaded plugin archive from a remote source. Raw is
// the single source of truth for the archive's content: the consumers parse it
// through ReadPackage where they need the manifest or digest (inside the
// mutation fence for Update), so the bytes a decision describes are always the
// bytes committed. ResolvedVersion is the canonical release version (a GitHub
// tag's optional leading v is normalized away); Source keeps the original tag
// spelling so a later update check resolves the same release line.
type FetchedPlugin struct {
	Raw             []byte
	Source          string
	ResolvedVersion string
}

// SourceFetcher resolves a source reference into one bounded plugin archive.
type SourceFetcher interface {
	Fetch(context.Context, string) (FetchedPlugin, error)
}

// GitHubSource resolves signed plugin releases from GitHub. It uses plain
// bounded HTTP and only allowlisted HTTPS hosts.
type GitHubSource struct {
	client *http.Client
}

// NewGitHubSource builds the production GitHub source client.
func NewGitHubSource() *GitHubSource {
	return NewGitHubSourceWithTransport(nil)
}

// NewGitHubSourceWithTransport accepts an injected transport for tests. The
// redirect and host policy stays on this type regardless of transport.
func NewGitHubSourceWithTransport(transport http.RoundTripper) *GitHubSource {
	client := &http.Client{
		Timeout:       sourceTimeout,
		CheckRedirect: checkSourceRedirect,
	}
	if transport != nil {
		client.Transport = transport
	}
	return &GitHubSource{client: client}
}

// Fetch resolves ref and downloads the selected .mvplugin asset. The archive
// shape, signature and digest-pin policy are verified by the consumer that
// parses Raw (ReadPackage), inside the mutation fence for a commit, so the
// bytes a decision describes are the bytes committed.
func (s *GitHubSource) Fetch(ctx context.Context, ref string) (FetchedPlugin, error) {
	if s == nil || s.client == nil {
		return FetchedPlugin{}, NewRefusal(fmt.Errorf("plugin source client is not configured"))
	}
	parsed, err := parseGitHubRef(ref)
	if err != nil {
		return FetchedPlugin{}, err
	}
	assetURL := parsed.assetURL
	tag := parsed.tag
	if assetURL == "" {
		release, err := s.fetchRelease(ctx, parsed.owner, parsed.repo, parsed.tag)
		if err != nil {
			return FetchedPlugin{}, err
		}
		tag = release.Tag
		assetURL = release.AssetURL
	}
	raw, err := s.fetchBytes(ctx, assetURL, MaxPackageArchiveBytes)
	if err != nil {
		return FetchedPlugin{}, err
	}
	resolved, err := releaseTagVersion(tag)
	if err != nil {
		return FetchedPlugin{}, err
	}
	source := sourceSchemeGitHub + parsed.owner + "/" + parsed.repo + "@" + tag
	return FetchedPlugin{
		Raw:             raw,
		Source:          source,
		ResolvedVersion: resolved,
	}, nil
}

type githubRef struct {
	owner    string
	repo     string
	tag      string
	assetURL string
}

type githubRelease struct {
	Tag      string
	AssetURL string
}

type releaseDocument struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		State              string `json:"state"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func parseGitHubRef(raw string) (ref githubRef, err error) {
	defer func() {
		if err != nil {
			err = NewRefusal(err)
		}
	}()
	if raw == "" || strings.TrimSpace(raw) != raw {
		return githubRef{}, fmt.Errorf("invalid plugin source")
	}
	if strings.HasPrefix(raw, sourceSchemeGitHub) {
		return parseGitHubShort(raw)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return githubRef{}, fmt.Errorf("invalid plugin source URL")
	}
	if parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return githubRef{}, fmt.Errorf("plugin source URL must be a clean HTTPS URL")
	}
	if parsed.Host != "github.com" {
		return githubRef{}, fmt.Errorf("plugin source host is not allowed")
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 6 || parts[2] != "releases" || parts[3] != "download" {
		return githubRef{}, fmt.Errorf("plugin source must be a GitHub release asset URL")
	}
	owner, repo, tag, asset := parts[0], parts[1], parts[4], parts[5]
	if err := validateGitHubIdentity(owner, repo); err != nil {
		return githubRef{}, err
	}
	if _, err := releaseTagVersion(tag); err != nil {
		return githubRef{}, err
	}
	if !pluginAssetPattern.MatchString(asset) {
		return githubRef{}, fmt.Errorf("plugin release asset is invalid")
	}
	return githubRef{owner: owner, repo: repo, tag: tag, assetURL: raw}, nil
}

func parseGitHubShort(raw string) (ref githubRef, err error) {
	defer func() {
		if err != nil {
			err = NewRefusal(err)
		}
	}()
	rest := strings.TrimPrefix(raw, sourceSchemeGitHub)
	at := strings.LastIndexByte(rest, '@')
	if at <= 0 || at == len(rest)-1 {
		return githubRef{}, fmt.Errorf("plugin source must include owner/repo@tag")
	}
	target := rest[at+1:]
	ownerRepo := rest[:at]
	slash := strings.IndexByte(ownerRepo, '/')
	if slash <= 0 || slash == len(ownerRepo)-1 {
		return githubRef{}, fmt.Errorf("plugin source must include owner/repo")
	}
	owner, repo := ownerRepo[:slash], ownerRepo[slash+1:]
	if err := validateGitHubIdentity(owner, repo); err != nil {
		return githubRef{}, err
	}
	if target != "latest" {
		if _, err := releaseTagVersion(target); err != nil {
			return githubRef{}, err
		}
	}
	return githubRef{owner: owner, repo: repo, tag: target}, nil
}

func validateGitHubIdentity(owner, repo string) (err error) {
	defer func() {
		if err != nil {
			err = NewRefusal(err)
		}
	}()
	if !githubNamePattern.MatchString(owner) || !githubNamePattern.MatchString(repo) {
		return fmt.Errorf("invalid GitHub owner or repository")
	}
	return nil
}

// releaseTagVersion normalizes a GitHub release tag to the canonical release
// grammar owned by version.go: one optional leading v is stripped and the
// remainder must validate. A non-version tag (a branch name, a date, a second
// v) is refused, never ordered lexically.
func releaseTagVersion(tag string) (version string, err error) {
	defer func() {
		if err != nil {
			err = NewRefusal(err)
		}
	}()
	version = strings.TrimPrefix(tag, "v")
	if err := millivolt.ValidateVersion(version); err != nil {
		return "", fmt.Errorf("plugin release tag is not a semantic version: %w", err)
	}
	return version, nil
}

func (s *GitHubSource) fetchRelease(ctx context.Context, owner, repo, tag string) (githubRelease, error) {
	endpoint := "https://api.github.com/repos/" + owner + "/" + repo + "/releases/latest"
	if tag != "latest" {
		endpoint = "https://api.github.com/repos/" + owner + "/" + repo + "/releases/tags/" + url.PathEscape(tag)
	}
	raw, err := s.fetchBytes(ctx, endpoint, sourceMaxReleaseJSON)
	if err != nil {
		return githubRelease{}, err
	}
	// The release document is GitHub's external API shape: unknown fields are
	// legitimate, so the strict adminjson boundary (which refuses them) does
	// not apply here. Every field this installer consumes is re-validated
	// below, the asset URL re-enters parseGitHubRef, and the archive itself
	// must pass ReadPackage plus the trust signature before installation.
	var doc releaseDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return githubRelease{}, NewRefusal(fmt.Errorf("invalid GitHub release document"))
	}
	if _, err := releaseTagVersion(doc.TagName); err != nil {
		return githubRelease{}, err
	}
	for _, asset := range doc.Assets {
		if asset.State != "" && asset.State != "uploaded" {
			continue
		}
		if !pluginAssetPattern.MatchString(asset.Name) {
			continue
		}
		ref, err := parseGitHubRef(asset.BrowserDownloadURL)
		if err != nil || ref.assetURL == "" {
			continue
		}
		return githubRelease{Tag: doc.TagName, AssetURL: ref.assetURL}, nil
	}
	return githubRelease{}, NewRefusal(fmt.Errorf("GitHub release has no %s asset", PackageArchiveSuffix))
}

// fetchBytes reads one initial source URL under an explicit byte cap. The
// host check reads Host (with port), exactly like the redirect policy, so a
// port-suffixed look-alike of an allowlisted host can never pass (R1-36).
func (s *GitHubSource) fetchBytes(ctx context.Context, rawURL string, limit int) ([]byte, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || !allowedSourceHosts[parsed.Host] {
		return nil, NewRefusal(fmt.Errorf("plugin source URL is not allowed"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "millivolt-plugin-installer")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, s.transportRefusal(req, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("plugin source returned HTTP %d", resp.StatusCode)
		// A source the operator named can be absent or forbidden, which is a
		// request refusal. Timeout, rate-limit and upstream fault responses
		// remain operational errors so the admin boundary answers 500.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 &&
			resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			return nil, NewRefusal(err)
		}
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > limit {
		return nil, NewRefusal(fmt.Errorf("plugin source exceeds the %d byte cap", limit))
	}
	return raw, nil
}

// transportRefusal maps every client failure to one static cause class. net/http
// overwrites a *url.Error's URL with the remote-chosen Location header after
// CheckRedirect refuses a hop and quotes an unparsable Location into the error
// text, so the raw client error must not leave this package. The only URL the
// result can carry is the validated initial URL of the request it names, and
// a class is chosen only by an errors.Is or errors.As predicate: no field of
// the client error is read, formatted or wrapped. A timeout keeps its context
// cause for the 500 mapping and for errors.Is callers.
func (s *GitHubSource) transportRefusal(req *http.Request, err error) error {
	var refusal *RefusalError
	if errors.As(err, &refusal) {
		return refusal
	}
	cause := errors.New("plugin source transport failed")
	var dnsErr *net.DNSError
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded):
		cause = &timeoutCause{dial: errors.Is(err, os.ErrDeadlineExceeded)}
	case errors.As(err, &dnsErr):
		cause = errors.New("plugin source host did not resolve")
	case isTLSFailure(err):
		cause = errors.New("plugin source certificate is not trusted")
	case errors.Is(err, syscall.ECONNREFUSED):
		cause = errors.New("plugin source connection was refused")
	case errors.Is(err, context.Canceled):
		cause = errors.New("plugin source request was canceled")
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return &url.Error{Op: uerr.Op, URL: req.URL.String(), Err: cause}
	}
	return cause
}

// timeoutCause is the timeout class. It always answers errors.Is for the
// context sentinel the 500 mapping and callers test, and a dial timeout (which
// reports the net deadline, not the context) also answers for os.ErrDeadlineExceeded.
type timeoutCause struct {
	dial bool
}

func (c *timeoutCause) Error() string {
	return "context deadline exceeded: plugin source transport timed out"
}

func (c *timeoutCause) Is(target error) bool {
	return target == context.DeadlineExceeded || (c.dial && target == os.ErrDeadlineExceeded)
}

// isTLSFailure reports a certificate verification failure in the transport
// error chain. Every arm is a type predicate, so the class carries no text
// from the peer's certificate.
func isTLSFailure(err error) bool {
	var verifyErr *tls.CertificateVerificationError
	var authorityErr x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalidErr x509.CertificateInvalidError
	return errors.As(err, &verifyErr) || errors.As(err, &authorityErr) ||
		errors.As(err, &hostErr) || errors.As(err, &invalidErr)
}

// checkSourceRedirect applies the same host policy to every redirect hop as
// to the initial URL: Host with port, HTTPS only, no userinfo or fragment.
// GitHub signs release-asset redirects with query parameters, so queries stay
// confined to the asset CDNs; API and github.com redirects stay query-free.
func checkSourceRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= sourceMaxRedirects {
		return NewRefusal(fmt.Errorf("too many plugin source redirects"))
	}
	if req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Fragment != "" {
		return NewRefusal(fmt.Errorf("plugin source redirect is not allowed"))
	}
	if req.URL.RawQuery != "" && !sourceAssetCDNHosts[req.URL.Host] {
		return NewRefusal(fmt.Errorf("plugin source redirect query is not allowed"))
	}
	if !allowedSourceHosts[req.URL.Host] {
		return NewRefusal(fmt.Errorf("plugin source redirect host is not allowed"))
	}
	return nil
}

// latestSource converts a pinned source into a latest-release query.
func latestSource(source string) (string, error) {
	ref, err := parseGitHubRef(source)
	if err != nil {
		return "", err
	}
	return sourceSchemeGitHub + ref.owner + "/" + ref.repo + "@latest", nil
}

// InstallSource fetches one signed remote archive and installs it through the
// same bounded core installer used by local uploads. The fetch runs outside
// the mutation fence; the signature check and the install check-and-commit
// run inside it.
func InstallSource(ctx context.Context, source, pluginDir, lockPath string, trust *Trust, fetcher SourceFetcher) (InstallReport, error) {
	if trust == nil || !trust.Configured() {
		return InstallReport{}, NewRefusal(fmt.Errorf("remote plugin installs require plugin_trust_file"))
	}
	if fetcher == nil {
		return InstallReport{}, errPluginSourceUnconfigured
	}
	fetched, err := fetcher.Fetch(ctx, source)
	if err != nil {
		return InstallReport{}, err
	}
	mutationMu.Lock()
	defer mutationMu.Unlock()
	return installRawLocked(fetched.Raw, pluginDir, lockPath, fetched.Source, trust, false)
}
