package credentialhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buildbarn/bb-storage/pkg/clock"
)

var durationPattern = regexp.MustCompile("^([0-9]+)(d|h|m|s|ms|ns)$")

// ParseDuration parses the value of --credential_helper_timeout or
// --credential_helper_cache_duration. Like Bazel, it only accepts a
// number followed by a single unit, or "0".
func ParseDuration(value string) (time.Duration, error) {
	if value == "0" {
		return 0, nil
	}
	match := durationPattern.FindStringSubmatch(value)
	if match == nil {
		return 0, fmt.Errorf("illegal duration %#v", value)
	}
	n, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("illegal duration %#v: %w", value, err)
	}
	unit := map[string]time.Duration{
		"d":  24 * time.Hour,
		"h":  time.Hour,
		"m":  time.Minute,
		"s":  time.Second,
		"ms": time.Millisecond,
		"ns": time.Nanosecond,
	}[match[2]]
	return time.Duration(n) * unit, nil
}

// Provider of credentials for URIs, obtained from credential helpers
// configured through --credential_helper. Credential helpers implement
// the Credential Helper Specification
// (https://github.com/EngFlow/credential-helper-spec).
type Provider struct {
	clock         clock.Clock
	timeout       time.Duration
	cacheDuration time.Duration
	workspacePath string
	defaultHelper string
	hostHelpers   map[string]string
	suffixHelpers map[string]string

	lock  sync.Mutex
	cache map[cacheKey]cacheEntry
}

type cacheKey struct {
	helper string
	uri    string
}

type cacheEntry struct {
	headers    map[string][]string
	expiration time.Time
}

// NewProviderFromFlags creates a Provider for the values of
// --credential_helper, which have the form [scope=]path. Like in
// Bazel, a scope is either a host name, or a host name prefixed with
// "*.", which matches the host and all of its subdomains. Helpers
// without a scope are used for all other URIs. A path starting with
// %workspace% is relative to the workspace, and a path without slashes
// is looked up through $PATH. Like in Bazel, helpers run in the
// workspace directory. Helpers that don't respond within the timeout
// fail. Credentials are cached until the expiration time the helper
// returns, or for the cache duration if it returns none.
func NewProviderFromFlags(values []string, timeout, cacheDuration time.Duration, workspacePath string, clock clock.Clock) (*Provider, error) {
	p := &Provider{
		clock:         clock,
		timeout:       timeout,
		cacheDuration: cacheDuration,
		workspacePath: workspacePath,
		hostHelpers:   map[string]string{},
		suffixHelpers: map[string]string{},
		cache:         map[cacheKey]cacheEntry{},
	}
	for _, value := range values {
		scope, helper, hasScope := strings.Cut(value, "=")
		if !hasScope {
			scope, helper = "", value
		}
		if helper == "" {
			return nil, fmt.Errorf("invalid --credential_helper=%#v: no path to a helper provided", value)
		}
		if strings.HasPrefix(helper, "%workspace%") {
			helper = workspacePath + strings.TrimPrefix(helper, "%workspace%")
		}
		switch {
		case !hasScope:
			p.defaultHelper = helper
		case strings.HasPrefix(scope, "*."):
			p.suffixHelpers[strings.TrimPrefix(scope, "*.")] = helper
		default:
			p.hostHelpers[scope] = helper
		}
	}
	return p, nil
}

// findHelper returns the path of the credential helper to use for a
// given host, using the same precedence as Bazel: a helper for the
// exact host, followed by a wildcard helper for the closest parent
// domain, followed by the default helper.
func (p *Provider) findHelper(host string) string {
	if host == "" {
		// URIs like unix:// have no host, in which case only
		// the default helper applies.
		return p.defaultHelper
	}
	if helper, ok := p.hostHelpers[host]; ok {
		return helper
	}
	for domain := host; ; {
		if helper, ok := p.suffixHelpers[domain]; ok {
			return helper
		}
		_, parent, ok := strings.Cut(domain, ".")
		if !ok {
			return p.defaultHelper
		}
		domain = parent
	}
}

// HasHelper returns whether a credential helper is configured for a
// given URI.
func (p *Provider) HasHelper(uri *url.URL) bool {
	return p.findHelper(uri.Hostname()) != ""
}

// getCredentialsResponse is the response of the "get" command of a
// credential helper.
type getCredentialsResponse struct {
	Headers map[string][]string `json:"headers"`
	Expires string              `json:"expires"`
}

// GetHeaders returns the headers that need to be attached to requests
// to a given URI, as returned by the credential helper configured for
// its host. If no helper is configured, no headers are returned.
func (p *Provider) GetHeaders(ctx context.Context, uri *url.URL) (map[string][]string, error) {
	helper := p.findHelper(uri.Hostname())
	if helper == "" {
		return nil, nil
	}

	key := cacheKey{helper: helper, uri: uri.String()}
	now := p.clock.Now()
	p.lock.Lock()
	entry, ok := p.cache[key]
	p.lock.Unlock()
	if ok && now.Before(entry.expiration) {
		return entry.headers, nil
	}

	request, err := json.Marshal(map[string]string{"uri": key.uri})
	if err != nil {
		return nil, err
	}
	ctxWithTimeout, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctxWithTimeout, helper, "get")
	cmd.Dir = p.workspacePath
	cmd.Stdin = bytes.NewReader(request)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("credential helper %#v failed for %#v: %w: %s", helper, key.uri, err, strings.TrimSpace(stderr.String()))
	}
	var response getCredentialsResponse
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		return nil, fmt.Errorf("credential helper %#v returned an invalid response for %#v: %w", helper, key.uri, err)
	}

	expiration := now.Add(p.cacheDuration)
	if response.Expires != "" {
		expiration, err = time.Parse(time.RFC3339, response.Expires)
		if err != nil {
			return nil, fmt.Errorf("credential helper %#v returned an invalid expiration time for %#v: %w", helper, key.uri, err)
		}
	}
	p.lock.Lock()
	p.cache[key] = cacheEntry{
		headers:    response.Headers,
		expiration: expiration,
	}
	p.lock.Unlock()
	return response.Headers, nil
}
