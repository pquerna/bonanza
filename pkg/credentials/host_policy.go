package credentials

import (
	"strings"

	"github.com/buildbarn/bb-storage/pkg/auth"
)

// HostPolicy decides which builds may obtain credentials for a set of
// hosts, and which workers may receive them.
type HostPolicy struct {
	// Names of hosts to which the policy applies. A name starting
	// with "*." matches all subdomains of the domain that follows.
	Hosts []string

	// Decides whether a build may obtain credentials for the hosts.
	// It is evaluated against the authentication metadata of the
	// client that created the build's grant.
	BuildAuthorizer auth.Authorizer

	// Decides whether a worker may receive credentials for the
	// hosts. It is evaluated against the authentication metadata
	// of the worker.
	WorkerAuthorizer auth.Authorizer
}

func (p *HostPolicy) matches(host string) bool {
	for _, pattern := range p.Hosts {
		if domain, ok := strings.CutPrefix(pattern, "*."); ok {
			if strings.HasSuffix(host, "."+domain) {
				return true
			}
		} else if host == pattern {
			return true
		}
	}
	return false
}
