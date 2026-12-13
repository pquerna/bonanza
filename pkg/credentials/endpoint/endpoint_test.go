package endpoint_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"bonanza.build/pkg/credentials/endpoint"
	"bonanza.build/pkg/credentials/helper"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeCredentialsClient is a client of the credential service that
// records the requests it receives.
type fakeCredentialsClient struct {
	credentials_pb.CredentialsClient

	lock     sync.Mutex
	requests []*credentials_pb.GetCredentialsRequest
	response *credentials_pb.GetCredentialsResponse
	err      error
}

func (c *fakeCredentialsClient) GetCredentials(ctx context.Context, request *credentials_pb.GetCredentialsRequest, opts ...grpc.CallOption) (*credentials_pb.GetCredentialsResponse, error) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.requests = append(c.requests, request)
	return c.response, c.err
}

// newBuildDirectories creates a directory that takes the place of the
// one in which the worker exposes the build directories of commands,
// containing a single build directory. Paths of UNIX sockets are
// limited in length, so the directory provided by the test framework
// can't be used.
func newBuildDirectories(t *testing.T) (string, string) {
	buildDirectoriesPath, err := os.MkdirTemp("/tmp", "endpoint_test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(buildDirectoriesPath) })
	buildDirectoryPath := filepath.Join(buildDirectoriesPath, "build")
	require.NoError(t, os.Mkdir(buildDirectoryPath, 0o777))
	require.NoError(t, os.Mkdir(filepath.Join(buildDirectoryPath, "root"), 0o777))
	return buildDirectoriesPath, buildDirectoryPath
}

func TestFactoryWithoutGrant(t *testing.T) {
	// Commands of builds that don't carry a grant should not be
	// offered any credentials. Nothing should be created in their
	// build directories.
	buildDirectoriesPath, buildDirectoryPath := newBuildDirectories(t)
	client := &fakeCredentialsClient{}
	factory := endpoint.NewFactory(client, buildDirectoriesPath, "/usr/bin/bonanza_credential_helper")

	e, err := factory.Start("build", nil, []string{"example.com"})
	require.NoError(t, err)
	require.Nil(t, e)

	entries, err := os.ReadDir(buildDirectoryPath)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "root", entries[0].Name())
}

func TestFactoryWithGrant(t *testing.T) {
	buildDirectoriesPath, buildDirectoryPath := newBuildDirectories(t)
	expires := time.Unix(1800000000, 0)
	client := &fakeCredentialsClient{
		response: credentials_pb.GetCredentialsResponse_builder{
			Headers: []*credentials_pb.Header{
				credentials_pb.Header_builder{
					Name:   "Authorization",
					Values: []string{"Basic YWxhZGRpbjpvcGVuOnNlc2FtZQ=="},
				}.Build(),
			},
			Expires: timestamppb.New(expires),
		}.Build(),
	}
	factory := endpoint.NewFactory(client, buildDirectoriesPath, "/usr/bin/bonanza_credential_helper")

	e, err := factory.Start("build", []byte("grant"), []string{"Example.com", "localhost"})
	require.NoError(t, err)
	require.NotNil(t, e)

	// While the command runs, the socket should exist next to the
	// input root, together with the helper under the names that
	// tools expect, and a configuration file for Docker that
	// doesn't contain any credentials.
	credentialsPath := filepath.Join(buildDirectoryPath, "credentials")
	credentialsInfo, err := os.Lstat(credentialsPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), credentialsInfo.Mode().Perm())
	socketPath := filepath.Join(credentialsPath, "socket")
	socketInfo, err := os.Lstat(socketPath)
	require.NoError(t, err)
	require.Equal(t, os.ModeSocket, socketInfo.Mode().Type())
	for _, name := range []string{"bonanza_credential_helper", "docker-credential-bonanza"} {
		target, err := os.Readlink(filepath.Join(credentialsPath, "bin", name))
		require.NoError(t, err)
		require.Equal(t, "/usr/bin/bonanza_credential_helper", target)
	}
	dockerConfig, err := os.ReadFile(filepath.Join(credentialsPath, "docker", "config.json"))
	require.NoError(t, err)
	require.JSONEq(t, `{"credsStore": "bonanza"}`, string(dockerConfig))
	entries, err := os.ReadDir(filepath.Join(buildDirectoryPath, "root"))
	require.NoError(t, err)
	require.Empty(t, entries)

	// Requests for hosts that the command may obtain credentials
	// for should be forwarded to the credential service, with the
	// grant of the build attached.
	getCredentials, err := helper.NewSocketCredentialsGetter(socketPath)
	require.NoError(t, err)
	ctx := context.Background()
	headers, gotExpires, err := getCredentials(ctx, "https://example.com/some/repo.git")
	require.NoError(t, err)
	require.Equal(t, http.Header{"Authorization": []string{"Basic YWxhZGRpbjpvcGVuOnNlc2FtZQ=="}}, headers)
	require.True(t, expires.Equal(gotExpires))
	require.Len(t, client.requests, 1)
	testutil.RequireEqualProto(t, credentials_pb.GetCredentialsRequest_builder{
		Grant: []byte("grant"),
		Uri:   "https://example.com/some/repo.git",
	}.Build(), client.requests[0])

	// The port number is not part of the host.
	_, _, err = getCredentials(ctx, "http://localhost:8080/")
	require.NoError(t, err)
	require.Len(t, client.requests, 2)

	// Host names are case insensitive, both in the list of hosts
	// of the action and in requests.
	_, _, err = getCredentials(ctx, "https://EXAMPLE.COM/")
	require.NoError(t, err)
	_, _, err = getCredentials(ctx, "https://LocalHost/")
	require.NoError(t, err)
	require.Len(t, client.requests, 4)

	// Requests for other hosts should be refused without
	// contacting the credential service. Hosts are matched
	// exactly.
	_, _, err = getCredentials(ctx, "https://sub.example.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.PermissionDenied, "Command is not permitted to obtain credentials for host \"sub.example.com\""), err)
	_, _, err = getCredentials(ctx, "https://Example.ORG/")
	testutil.RequireEqualStatus(t, status.Error(codes.PermissionDenied, "Command is not permitted to obtain credentials for host \"example.org\""), err)
	_, _, err = getCredentials(ctx, "example.com")
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "URI \"example.com\" has no host"), err)
	require.Len(t, client.requests, 4)

	// Errors of the credential service, such as the grant having
	// expired, should be passed on.
	client.lock.Lock()
	client.response = nil
	client.err = status.Error(codes.Unauthenticated, "Grant is unknown or has expired")
	client.lock.Unlock()
	_, _, err = getCredentials(ctx, "https://example.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.Unauthenticated, "Failed to obtain credentials for host \"example.com\" from the credential service: Grant is unknown or has expired"), err)

	client.lock.Lock()
	client.err = status.Error(codes.Unavailable, "Server offline")
	client.lock.Unlock()
	_, _, err = getCredentials(ctx, "https://example.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Failed to obtain credentials for host \"example.com\" from the credential service: Server offline"), err)

	// After the command has finished, the socket and all other
	// files should be gone. All hosts for which credentials were
	// requested should be reported, including refused ones.
	requestedHosts, err := e.Close()
	require.NoError(t, err)
	require.Equal(t, []string{"example.com", "example.org", "localhost", "sub.example.com"}, requestedHosts)
	_, err = os.Lstat(socketPath)
	require.True(t, os.IsNotExist(err))
	entries, err = os.ReadDir(buildDirectoryPath)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "root", entries[0].Name())

	// Closing more than once should be safe.
	e.Close()
}

func TestFactoryTooManyHosts(t *testing.T) {
	// A command that requests credentials for more hosts than can
	// be recorded should not be served any further. An error
	// should be reported instead of an incomplete list of hosts.
	buildDirectoriesPath, _ := newBuildDirectories(t)
	client := &fakeCredentialsClient{
		response: &credentials_pb.GetCredentialsResponse{},
	}
	factory := endpoint.NewFactory(client, buildDirectoriesPath, "/usr/bin/bonanza_credential_helper")
	e, err := factory.Start("build", []byte("grant"), []string{"example.com"})
	require.NoError(t, err)
	getCredentials, err := helper.NewSocketCredentialsGetter(filepath.Join(buildDirectoriesPath, "build", "credentials", "socket"))
	require.NoError(t, err)
	ctx := context.Background()

	// Requesting the same host repeatedly should not count.
	for i := 0; i < 1000; i++ {
		_, _, err := getCredentials(ctx, fmt.Sprintf("https://example.com/%d", i))
		require.NoError(t, err)
	}
	for i := 0; i < 999; i++ {
		_, _, err := getCredentials(ctx, fmt.Sprintf("https://host%d.example.org/", i))
		testutil.RequireEqualStatus(t, status.Errorf(codes.PermissionDenied, "Command is not permitted to obtain credentials for host \"host%d.example.org\"", i), err)
	}
	_, _, err = getCredentials(ctx, "https://example.com/")
	require.NoError(t, err)
	require.Len(t, client.requests, 1001)

	// The host that exceeds the limit, and all requests that
	// follow, even for hosts that were requested before.
	_, _, err = getCredentials(ctx, "https://one-too-many.example.org/")
	testutil.RequireEqualStatus(t, status.Error(codes.ResourceExhausted, "Command requested credentials for more than 1000 hosts"), err)
	_, _, err = getCredentials(ctx, "https://example.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.ResourceExhausted, "Command requested credentials for more than 1000 hosts"), err)
	require.Len(t, client.requests, 1001)

	requestedHosts, err := e.Close()
	testutil.RequireEqualStatus(t, status.Error(codes.ResourceExhausted, "Command requested credentials for more than 1000 hosts"), err)
	require.Nil(t, requestedHosts)
}

func TestFactoryStartFailure(t *testing.T) {
	// If the endpoint can't be created, nothing should be left
	// behind.
	buildDirectoriesPath, buildDirectoryPath := newBuildDirectories(t)
	factory := endpoint.NewFactory(&fakeCredentialsClient{}, buildDirectoriesPath, "/usr/bin/bonanza_credential_helper")

	_, err := factory.Start("nonexistent", []byte("grant"), nil)
	require.Error(t, err)

	// A path that exceeds the maximum length of UNIX socket paths.
	longName := "a_very_long_name_of_a_build_directory_that_exceeds_the_maximum_length_of_paths_of_unix_sockets_on_any_operating_system"
	longBuildDirectoryPath := filepath.Join(buildDirectoriesPath, longName)
	require.NoError(t, os.Mkdir(longBuildDirectoryPath, 0o777))
	_, err = factory.Start(longName, []byte("grant"), nil)
	require.ErrorContains(t, err, "Failed to create credentials socket")
	entries, err := os.ReadDir(longBuildDirectoryPath)
	require.NoError(t, err)
	require.Empty(t, entries)

	entries, err = os.ReadDir(buildDirectoryPath)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}
