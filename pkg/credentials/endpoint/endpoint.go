package endpoint

import (
	"context"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// DirectoryName is the name of the directory that is created
	// inside the build directory of a command that is offered
	// credentials. It is a sibling of the input root directory,
	// meaning that it is never captured as an output of the
	// command.
	DirectoryName = "credentials"

	// SocketName is the name of the UNIX socket inside the
	// directory on which the CommandCredentials service is served.
	SocketName = "socket"

	// HelperDirectoryName is the name of the directory inside the
	// directory that needs to be added to PATH. It contains
	// bonanza_credential_helper under the names HelperName and
	// DockerHelperName.
	HelperDirectoryName = "bin"

	// HelperName is the name under which bonanza_credential_helper
	// acts as a credential helper for Bazel and Git.
	HelperName = "bonanza_credential_helper"

	// DockerHelperName is the name under which
	// bonanza_credential_helper acts as a credential helper for
	// Docker. Docker runs the credential helper named "bonanza"
	// as "docker-credential-bonanza".
	DockerHelperName = "docker-credential-bonanza"

	// DockerConfigDirectoryName is the name of the directory inside
	// the directory to which DOCKER_CONFIG can be pointed. It
	// contains a config.json that makes Docker clients use
	// DockerHelperName for all registries.
	DockerConfigDirectoryName = "docker"

	dockerConfig = "{\"credsStore\": \"bonanza\"}\n"

	// Limits on the hosts that are recorded, as commands can
	// request credentials for arbitrarily many hosts. A command
	// that exceeds the count is not served any further.
	maximumHostLengthBytes     = 253
	maximumRequestedHostsCount = 1000
)

// Factory of endpoints through which commands can obtain credentials.
type Factory struct {
	client               credentials_pb.CredentialsClient
	buildDirectoriesPath string
	helperPath           string
}

// NewFactory creates a Factory of endpoints through which commands can
// obtain credentials from a credential service.
//
// The path at which the worker can access the build directories of
// commands needs to be provided, as UNIX sockets can only be created
// through the operating system. helperPath is the path at which
// commands can access the bonanza_credential_helper executable.
func NewFactory(client credentials_pb.CredentialsClient, buildDirectoriesPath, helperPath string) *Factory {
	return &Factory{
		client:               client,
		buildDirectoriesPath: buildDirectoriesPath,
		helperPath:           helperPath,
	}
}

// Start serving credentials to a command whose build directory has
// the provided name, on a UNIX socket that is created inside of it. The
// command may only obtain credentials for the provided hosts, which
// are requested from the credential service on behalf of the build
// that was issued the grant.
//
// If the build that the command belongs to does not carry a grant, the
// command is not offered any credentials. Nothing is created in the
// build directory, and nil is returned.
//
// The endpoint is only as private as the build directory of the
// command. Any process that can reach the socket can obtain the
// credentials that the command may obtain. If the runner runs all
// commands as the same user, without placing them in separate
// namespaces, a command can find the build directories of commands
// that run concurrently on the same worker (e.g., through /proc), and
// connect to their sockets. Handing the command a secret to present
// would not prevent this, as such a process can read it from
// /proc/<pid>/environ just the same. Endpoints should therefore only
// be enabled on workers that isolate commands from each other, and
// the host policies of the credential service should only let those
// workers receive credentials.
//
// TODO: Verify the peer of each connection using SO_PEERCRED against
// the process tree of the command, so that other processes are
// refused even if they can reach the socket.
func (f *Factory) Start(buildDirectoryName string, grant []byte, hosts []string) (*Endpoint, error) {
	if len(grant) == 0 {
		return nil, nil
	}

	// Request permissions that only grant access to the owner. The
	// virtual file system in which build directories reside does
	// not store permissions: it reports all files as being owned
	// by the user that the worker is configured to use for build
	// directories, which is the one the runner runs commands as,
	// and as being accessible to anyone. Permissions therefore
	// don't get in the way of runners that run commands as
	// another user than the worker's, but they don't keep other
	// users out either. What does is that the mount as a whole is
	// only accessible to other users if the worker is configured
	// to permit it, and that the directory containing the build
	// directories cannot be listed.
	directoryPath := filepath.Join(f.buildDirectoriesPath, buildDirectoryName, DirectoryName)
	if err := os.Mkdir(directoryPath, 0o700); err != nil {
		return nil, util.StatusWrap(err, "Failed to create credentials directory")
	}
	e := &Endpoint{
		directoryPath:  directoryPath,
		client:         f.client,
		grant:          grant,
		permittedHosts: map[string]struct{}{},
		requestedHosts: map[string]struct{}{},
	}
	for _, host := range hosts {
		// Host names are case insensitive.
		e.permittedHosts[strings.ToLower(host)] = struct{}{}
	}
	if err := e.start(f.helperPath); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

// Endpoint through which a single command can obtain credentials.
type Endpoint struct {
	credentials_pb.UnimplementedCommandCredentialsServer

	directoryPath  string
	client         credentials_pb.CredentialsClient
	grant          []byte
	permittedHosts map[string]struct{}
	server         *grpc.Server

	lock                   sync.Mutex
	requestedHosts         map[string]struct{}
	requestedHostsExceeded bool
}

func (e *Endpoint) start(helperPath string) error {
	// Let the helper be found in PATH under the names that Bazel,
	// Git and Docker expect.
	helperDirectoryPath := filepath.Join(e.directoryPath, HelperDirectoryName)
	if err := os.Mkdir(helperDirectoryPath, 0o700); err != nil {
		return util.StatusWrap(err, "Failed to create credential helper directory")
	}
	for _, name := range []string{HelperName, DockerHelperName} {
		if err := os.Symlink(helperPath, filepath.Join(helperDirectoryPath, name)); err != nil {
			return util.StatusWrapf(err, "Failed to create symbolic link for credential helper %#v", name)
		}
	}

	// Configuration that makes Docker clients use the helper. It
	// does not contain any credentials.
	dockerConfigDirectoryPath := filepath.Join(e.directoryPath, DockerConfigDirectoryName)
	if err := os.Mkdir(dockerConfigDirectoryPath, 0o700); err != nil {
		return util.StatusWrap(err, "Failed to create Docker configuration directory")
	}
	if err := os.WriteFile(filepath.Join(dockerConfigDirectoryPath, "config.json"), []byte(dockerConfig), 0o600); err != nil {
		return util.StatusWrap(err, "Failed to create Docker configuration file")
	}

	listener, err := net.Listen("unix", filepath.Join(e.directoryPath, SocketName))
	if err != nil {
		return util.StatusWrap(err, "Failed to create credentials socket")
	}
	e.server = grpc.NewServer()
	credentials_pb.RegisterCommandCredentialsServer(e.server, e)
	go e.server.Serve(listener)
	return nil
}

// Close the endpoint, removing the UNIX socket and all other files
// that were created in the build directory of the command.
//
// The names of the hosts for which the command requested credentials
// are returned in lower case and in sorted order. This includes hosts
// for which the command was not permitted to obtain them.
//
// If the command requested credentials for more hosts than can be
// recorded, an error is returned instead of an incomplete list, so
// that callers never mistake it for a complete one.
func (e *Endpoint) Close() ([]string, error) {
	if e.server != nil {
		// This also removes the socket from the file system.
		e.server.Stop()
		e.server = nil
	}
	os.RemoveAll(e.directoryPath)

	e.lock.Lock()
	defer e.lock.Unlock()
	if e.requestedHostsExceeded {
		return nil, errTooManyHosts
	}
	requestedHosts := make([]string, 0, len(e.requestedHosts))
	for host := range e.requestedHosts {
		requestedHosts = append(requestedHosts, host)
	}
	slices.Sort(requestedHosts)
	return requestedHosts, nil
}

var errTooManyHosts = status.Errorf(codes.ResourceExhausted, "Command requested credentials for more than %d hosts", maximumRequestedHostsCount)

// GetCredentials is called by bonanza_credential_helper to obtain the
// credentials that the command needs to access a URI.
func (e *Endpoint) GetCredentials(ctx context.Context, request *credentials_pb.GetCommandCredentialsRequest) (*credentials_pb.GetCredentialsResponse, error) {
	uri, err := url.Parse(request.GetUri())
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid URI")
	}
	// Host names are case insensitive.
	host := strings.ToLower(uri.Hostname())
	if host == "" {
		return nil, status.Errorf(codes.InvalidArgument, "URI %#v has no host", request.GetUri())
	}
	if len(host) > maximumHostLengthBytes {
		return nil, status.Error(codes.InvalidArgument, "URI has a host name that is too long")
	}

	// Record the host. If more hosts are requested than can be
	// recorded, stop serving the command altogether, as the list
	// of hosts that it requested is then no longer complete.
	e.lock.Lock()
	if _, ok := e.requestedHosts[host]; !ok && !e.requestedHostsExceeded {
		if len(e.requestedHosts) < maximumRequestedHostsCount {
			e.requestedHosts[host] = struct{}{}
		} else {
			e.requestedHostsExceeded = true
		}
	}
	requestedHostsExceeded := e.requestedHostsExceeded
	e.lock.Unlock()
	if requestedHostsExceeded {
		return nil, errTooManyHosts
	}

	// Don't let the credential service know about hosts for which
	// the command may not obtain credentials.
	if _, ok := e.permittedHosts[host]; !ok {
		return nil, status.Errorf(codes.PermissionDenied, "Command is not permitted to obtain credentials for host %#v", host)
	}

	response, err := e.client.GetCredentials(ctx, credentials_pb.GetCredentialsRequest_builder{
		Grant: e.grant,
		Uri:   request.GetUri(),
	}.Build())
	if err != nil {
		return nil, util.StatusWrapf(err, "Failed to obtain credentials for host %#v from the credential service", host)
	}
	return response, nil
}
