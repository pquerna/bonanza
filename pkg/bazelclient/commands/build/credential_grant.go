package build

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/credentialhelper"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"google.golang.org/protobuf/types/known/durationpb"
)

// createCredentialGrant obtains a grant from the credential service
// that the build carries, so that workers can obtain the credentials
// they need on its behalf. Credentials for the hosts provided through
// --credential_host are obtained from the credential helper configured
// for the host, or otherwise read from the user's .netrc file, and
// handed to the credential service. They are never sent to the
// builder.
//
// The response also contains a statement signed by the credential
// service of which hosts the build may obtain credentials for. It
// contains no secrets, and is provided to the builder as the value of
// CredentialAuthorization.
//
// If no credential service is configured, no grant is created, and
// workers obtain no credentials.
func createCredentialGrant(ctx context.Context, logger logging.Logger, commonFlags *arguments.CommonFlags, credentialHelpers *credentialhelper.Provider, lifetime time.Duration) *credentials_pb.CreateGrantResponse {
	if commonFlags.CredentialService == "" {
		if len(commonFlags.CredentialHost) > 0 {
			logger.Fatal(formatted.Text("--credential_host requires --credential_service to be set"))
		}
		return &credentials_pb.CreateGrantResponse{}
	}

	var hostCredentials []*credentials_pb.HostCredentials
	var netrcPath string
	var netrcHeaders map[string]http.Header
	for _, host := range slices.Sorted(slices.Values(commonFlags.CredentialHost)) {
		// Like Bazel, prefer credentials returned by a credential
		// helper over those in .netrc. Unlike Bazel, which passes
		// the helper the URL that is downloaded, the helper is
		// passed the root URL of the host, as the credentials are
		// used for any URL on the host.
		//
		// Unlike Bazel, which doesn't consult .netrc for hosts
		// for which a credential helper is configured, .netrc
		// is also used if the helper returns no credentials. A
		// helper without a scope, which is what identifies the
		// build to the credential service, would otherwise have
		// to provide the credentials for all of these hosts.
		//
		// TODO: Let grants expire when credentials returned by a
		// helper do, instead of handing out expired credentials.
		hostURL := &url.URL{Scheme: "https", Host: host, Path: "/"}
		var headers map[string][]string
		if credentialHelpers.HasHelper(hostURL) {
			var err error
			headers, err = credentialHelpers.GetHeaders(ctx, hostURL)
			if err != nil {
				logger.Fatal(formatted.Textf("Failed to obtain credentials for --credential_host=%#v: %s", host, err))
			}
		}
		hasHeaders := false
		for _, values := range headers {
			hasHeaders = hasHeaders || len(values) > 0
		}
		if !hasHeaders {
			if netrcHeaders == nil {
				netrcPath, netrcHeaders = readNetrc(logger)
			}
			var ok bool
			headers, ok = netrcHeaders[host]
			if !ok {
				logger.Fatal(formatted.Textf("No credential helper provides credentials for --credential_host=%#v, and %#v contains no credentials for it", host, netrcPath))
			}
		}
		var headerMessages []*credentials_pb.Header
		for _, name := range slices.Sorted(maps.Keys(headers)) {
			headerMessages = append(headerMessages, credentials_pb.Header_builder{
				Name:   name,
				Values: headers[name],
			}.Build())
		}
		hostCredentials = append(hostCredentials, credentials_pb.HostCredentials_builder{
			Host:    host,
			Headers: headerMessages,
		}.Build())
	}

	credentialServiceConnection, err := newGRPCClient(commonFlags.CredentialService, credentialHelpers)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create gRPC client for --credential_service=%#v: %s", commonFlags.CredentialService, err))
	}
	defer credentialServiceConnection.Close()
	response, err := credentials_pb.NewCredentialsClient(credentialServiceConnection).CreateGrant(ctx, credentials_pb.CreateGrantRequest_builder{
		HostCredentials: hostCredentials,
		Lifetime:        durationpb.New(lifetime),
	}.Build())
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create credential grant: %s", err))
	}
	return response
}

// readNetrc reads the user's .netrc file, located the same way Bazel
// does, and returns the headers it provides for each host.
func readNetrc(logger logging.Logger) (string, map[string]http.Header) {
	netrcPath := os.Getenv("NETRC")
	if netrcPath == "" {
		homeDirectory, err := os.UserHomeDir()
		if err != nil {
			logger.Fatal(formatted.Textf("Failed to obtain home directory to locate .netrc: %s", err))
		}
		netrcPath = filepath.Join(homeDirectory, ".netrc")
	}
	netrcData, err := os.ReadFile(netrcPath)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to read %#v: %s", netrcPath, err))
	}
	netrcHeaders, err := credentials.ParseNetrc(netrcData)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to parse %#v: %s", netrcPath, err))
	}
	return netrcPath, netrcHeaders
}
