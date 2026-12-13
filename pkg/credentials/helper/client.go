package helper

import (
	"context"
	"net"
	"net/http"
	"time"

	credentials_pb "bonanza.build/pkg/proto/credentials"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// SocketEnvironmentVariable is the name of the environment variable
// through which the worker tells bonanza_credential_helper where the
// UNIX socket is located on which it serves credentials to the
// command.
const SocketEnvironmentVariable = "BONANZA_CREDENTIAL_SOCKET"

// NewSocketCredentialsGetter creates a CredentialsGetter that obtains
// credentials from the worker running the command, which serves the
// CommandCredentials service on a UNIX socket at the provided path.
func NewSocketCredentialsGetter(socketPath string) (CredentialsGetter, error) {
	connection, err := grpc.NewClient(
		// The address is not used, as the dialer below always
		// connects to the socket.
		"passthrough:///bonanza_worker",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		}),
	)
	if err != nil {
		return nil, err
	}
	client := credentials_pb.NewCommandCredentialsClient(connection)
	return func(ctx context.Context, uri string) (http.Header, time.Time, error) {
		response, err := client.GetCredentials(ctx, credentials_pb.GetCommandCredentialsRequest_builder{
			Uri: uri,
		}.Build())
		if err != nil {
			return nil, time.Time{}, err
		}
		headers := http.Header{}
		for _, header := range response.GetHeaders() {
			for _, value := range header.GetValues() {
				headers.Add(header.GetName(), value)
			}
		}
		var expires time.Time
		if response.HasExpires() {
			expires = response.GetExpires().AsTime()
		}
		return headers, expires, nil
	}, nil
}
