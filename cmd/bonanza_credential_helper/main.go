package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bonanza.build/pkg/credentials/helper"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// bonanza_credential_helper lets a command obtain credentials from the
// worker that runs it. It is a credential helper for Bazel (and other
// tools that implement the Credential Helper Specification), for Git
// when run as "bonanza_credential_helper git", and for Docker clients
// when run as "docker-credential-bonanza".
//
// It only works inside commands that belong to builds that carry a
// grant, for which the worker sets the environment variable that names
// the UNIX socket on which it serves credentials. It does not store
// credentials anywhere.
func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, time.Minute)
	defer cancelTimeout()

	getCredentials := func(ctx context.Context, uri string) (http.Header, time.Time, error) {
		return nil, time.Time{}, status.Errorf(codes.FailedPrecondition, "Environment variable %s is not set, meaning that this command is not offered any credentials", helper.SocketEnvironmentVariable)
	}
	if socketPath := os.Getenv(helper.SocketEnvironmentVariable); socketPath != "" {
		var err error
		getCredentials, err = helper.NewSocketCredentialsGetter(socketPath)
		if err != nil {
			getCredentials = func(ctx context.Context, uri string) (http.Header, time.Time, error) {
				return nil, time.Time{}, err
			}
		}
	}
	os.Exit(helper.Run(ctx, os.Args[0], os.Args[1:], os.Stdin, os.Stdout, os.Stderr, getCredentials))
}
