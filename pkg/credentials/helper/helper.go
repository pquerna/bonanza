package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CredentialsGetter obtains the HTTP headers containing the
// credentials that are needed to access a URI, and the time at which
// these expire. The time is zero if it isn't known.
//
// Errors are gRPC statuses. PERMISSION_DENIED means that no
// credentials may be obtained for the host of the URI.
type CredentialsGetter func(ctx context.Context, uri string) (http.Header, time.Time, error)

// Run the credential helper, speaking the protocol of the tool that
// invoked it:
//
//   - If the program is named "docker-credential-*", the protocol of
//     Docker credential helpers is used.
//   - If the first argument is "git", the protocol of Git credential
//     helpers is used. Git appends the operation to perform.
//   - Otherwise, the Credential Helper Specification is used, which
//     is the protocol of Bazel's --credential_helper.
//
// The exit code of the process is returned.
func Run(ctx context.Context, programName string, args []string, stdin io.Reader, stdout, stderr io.Writer, getCredentials CredentialsGetter) int {
	baseName := filepath.Base(programName)
	if strings.HasPrefix(baseName, "docker-credential-") {
		// Docker credential helpers report errors on stdout.
		if err := runDocker(ctx, baseName, args, stdin, stdout, stderr, getCredentials); err != nil {
			fmt.Fprintln(stdout, err)
			return 1
		}
		return 0
	}

	// Only write output upon success, so that tools never get to
	// see partial output.
	var output bytes.Buffer
	var err error
	if len(args) > 0 && args[0] == "git" {
		err = runGit(ctx, args[1:], stdin, &output, getCredentials)
	} else {
		err = runBazel(ctx, baseName, args, stdin, &output, getCredentials)
	}
	if err == nil {
		_, err = stdout.Write(output.Bytes())
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: %s\n", baseName, err)
		return 1
	}
	return 0
}

// formatError converts an error returned by CredentialsGetter to one
// that is suitable for display. For gRPC statuses, only the message
// is used, as the code is of little use to users.
func formatError(uri string, err error) error {
	if s, ok := status.FromError(err); ok {
		return fmt.Errorf("failed to obtain credentials for %#v: %s", uri, s.Message())
	}
	return fmt.Errorf("failed to obtain credentials for %#v: %w", uri, err)
}

// parseAuthorization splits the value of an Authorization header into
// its authentication scheme and the parameters that follow it.
func parseAuthorization(authorization string) (scheme, parameters string, err error) {
	scheme, parameters, ok := strings.Cut(authorization, " ")
	if !ok || scheme == "" || parameters == "" {
		return "", "", errors.New("credentials contain a malformed Authorization header")
	}
	return scheme, strings.TrimLeft(parameters, " "), nil
}

// decodeBasicCredentials extracts the username and password from the
// parameters of an Authorization header using the "Basic" scheme.
func decodeBasicCredentials(parameters string) (username, password string, err error) {
	decoded, err := base64.StdEncoding.DecodeString(parameters)
	if err != nil {
		return "", "", errors.New("credentials contain a malformed \"Basic\" Authorization header")
	}
	username, password, ok := strings.Cut(string(decoded), ":")
	if !ok {
		return "", "", errors.New("credentials contain a malformed \"Basic\" Authorization header")
	}
	return username, password, nil
}

// getAuthorization returns the value of the Authorization header that
// is part of a set of credentials, or an empty string if there are no
// credentials. The protocols of Git and Docker cannot express any
// other header.
func getAuthorization(uri string, headers http.Header) (string, error) {
	var authorization string
	for name, values := range headers {
		if len(values) == 0 {
			continue
		}
		if http.CanonicalHeaderKey(name) != "Authorization" || len(values) != 1 {
			return "", fmt.Errorf("credentials for %#v consist of more than a single Authorization header, which this protocol does not support", uri)
		}
		authorization = values[0]
	}
	return authorization, nil
}

// Bazel: the Credential Helper Specification.
//
// https://github.com/EngFlow/credential-helper-spec/blob/main/spec.md

type bazelGetCredentialsRequest struct {
	URI string `json:"uri"`
}

type bazelGetCredentialsResponse struct {
	Headers map[string][]string `json:"headers"`
	Expires string              `json:"expires,omitempty"`
}

func runBazel(ctx context.Context, baseName string, args []string, stdin io.Reader, stdout io.Writer, getCredentials CredentialsGetter) error {
	if len(args) == 0 || args[0] != "get" {
		// "If [...] the command is unspecified, the Credential
		// Helper SHOULD print usage instructions and indicate
		// that the invocation failed."
		return fmt.Errorf("usage: %s get < request.json, or %s git <get|store|erase>", baseName, baseName)
	}
	var request bazelGetCredentialsRequest
	if err := json.NewDecoder(stdin).Decode(&request); err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}
	if request.URI == "" {
		return errors.New("invalid request: no \"uri\" provided")
	}
	headers, expires, err := getCredentials(ctx, request.URI)
	if err != nil {
		// "When seeing unsupported input (e.g., an unexpected
		// protocol or domain of the provided URI), the
		// Credential Helper SHOULD return an error indicating
		// the unsupported input instead of returning an
		// output." This is why hosts for which no credentials
		// may be obtained are reported as errors.
		return formatError(request.URI, err)
	}
	response := bazelGetCredentialsResponse{
		Headers: map[string][]string{},
	}
	for name, values := range headers {
		response.Headers[name] = values
	}
	if !expires.IsZero() {
		response.Expires = expires.UTC().Format(time.RFC3339)
	}
	return json.NewEncoder(stdout).Encode(response)
}

// Git: gitcredentials(7), "CUSTOM HELPERS", and git-credential(1),
// "INPUT/OUTPUT FORMAT".
//
// https://git-scm.com/docs/gitcredentials/2.46.0#_custom_helpers
// https://git-scm.com/docs/git-credential/2.46.0#IOFMT

func writeGitAttribute(w io.Writer, key, value string) error {
	// "The value may contain any bytes except newline or NUL."
	if strings.ContainsAny(value, "\n\x00") {
		return fmt.Errorf("value of %#v contains characters that cannot be provided to Git", key)
	}
	_, err := fmt.Fprintf(w, "%s=%s\n", key, value)
	return err
}

func runGit(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, getCredentials CredentialsGetter) error {
	if len(args) == 0 {
		return errors.New("no operation provided, while Git always appends one")
	}
	switch args[0] {
	case "get":
	case "capability":
		// "CAPABILITY INPUT/OUTPUT FORMAT": helpers may
		// announce their capabilities the same way as
		// "git credential capability" does.
		_, err := io.WriteString(stdout, "version 0\ncapability authtype\n")
		return err
	default:
		// "If it does not support the requested operation
		// (e.g., a read-only store or generator), it should
		// silently ignore the request. If a helper receives
		// any other operation, it should silently ignore the
		// request." This covers "store" and "erase".
		io.Copy(io.Discard, stdin)
		return nil
	}

	// "The list of attributes is terminated by a blank line or
	// end-of-file."
	var protocol, host, path string
	gitHasAuthtypeCapability := false
	scanner := bufio.NewScanner(stdin)
	// "A line, including the trailing newline, may not exceed
	// 65535 bytes."
	scanner.Buffer(nil, 65536)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			break
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("invalid credential line %#v", line)
		}
		switch key {
		case "protocol":
			protocol = value
		case "host":
			host = value
		case "path":
			path = value
		case "capability[]":
			// "This signals that Git, or the helper, as
			// appropriate, supports the capability in
			// question."
			if value == "authtype" {
				gitHasAuthtypeCapability = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("failed to read credential description: %w", err)
	}

	// "A helper is free to produce [...] no values at all if it
	// has nothing useful to provide." Git uses credential helpers
	// for protocols other than HTTP as well (e.g., IMAP and SMTP),
	// for which no credentials can be obtained.
	if (protocol != "http" && protocol != "https") || host == "" {
		return nil
	}
	// The path is only provided if credential.useHttpPath is set.
	// "host: [...] This includes the port number if one was
	// specified."
	uri := protocol + "://" + host + "/" + strings.TrimPrefix(path, "/")
	headers, expires, err := getCredentials(ctx, uri)
	if err != nil {
		return formatError(uri, err)
	}
	authorization, err := getAuthorization(uri, headers)
	if err != nil {
		return err
	}
	if authorization == "" {
		return nil
	}
	scheme, parameters, err := parseAuthorization(authorization)
	if err != nil {
		return err
	}

	if strings.EqualFold(scheme, "Basic") {
		username, password, err := decodeBasicCredentials(parameters)
		if err != nil {
			return err
		}
		if err := writeGitAttribute(stdout, "username", username); err != nil {
			return err
		}
		if err := writeGitAttribute(stdout, "password", password); err != nil {
			return err
		}
		if !expires.IsZero() {
			// "password_expiry_utc: [...] Represented as
			// Unix time UTC, seconds since 1970." Versions
			// of Git that don't know it discard it.
			return writeGitAttribute(stdout, "password_expiry_utc", strconv.FormatInt(expires.Unix(), 10))
		}
		return nil
	}

	// Any other scheme can only be provided as a pre-encoded
	// credential. "authtype: [...] This value should not be sent
	// unless the appropriate capability (see below) is provided on
	// input." Git announces the capability since version 2.46.
	if !gitHasAuthtypeCapability {
		return fmt.Errorf("the credentials for %#v use the %#v authentication scheme, while this version of Git only supports \"Basic\"; Git 2.46 or later is required", uri, scheme)
	}
	// "A capability[] directive must precede any value depending
	// on it and these directives should be the first item
	// announced in the protocol."
	if err := writeGitAttribute(stdout, "capability[]", "authtype"); err != nil {
		return err
	}
	// "For HTTP, Git concatenates the authtype value and this
	// value with a single space to determine the Authorization
	// header."
	if err := writeGitAttribute(stdout, "authtype", scheme); err != nil {
		return err
	}
	if err := writeGitAttribute(stdout, "credential", parameters); err != nil {
		return err
	}
	// "ephemeral: This boolean value indicates, if true, that the
	// value in the credential field should not be saved by the
	// credential helper because its usefulness is limited in
	// time." This keeps other configured helpers from storing it.
	return writeGitAttribute(stdout, "ephemeral", "true")
}

// Docker: the protocol of docker-credential-helpers.
//
// https://github.com/docker/docker-credential-helpers#development

// dockerCredentialsNotFoundMessage is the message with which helpers
// report that they have no credentials for a server, which clients
// tell apart from other errors. It is
// credentials.errCredentialsNotFoundMessage of
// github.com/docker/docker-credential-helpers.
const dockerCredentialsNotFoundMessage = "credentials not found in native keychain"

type dockerCredentials struct {
	ServerURL string
	Username  string
	Secret    string
}

func runDocker(ctx context.Context, baseName string, args []string, stdin io.Reader, stdout, stderr io.Writer, getCredentials CredentialsGetter) error {
	if len(args) != 1 {
		return fmt.Errorf("Usage: %s <store|get|erase|list|version>", baseName)
	}
	switch args[0] {
	case "get":
	case "store", "erase":
		// Credentials can't be stored or erased by commands.
		// Pretend that this succeeded, as "docker login" and
		// "docker logout" would fail otherwise.
		io.Copy(io.Discard, stdin)
		return nil
	case "list":
		// Credentials can only be requested by URL.
		_, err := io.WriteString(stdout, "{}\n")
		return err
	case "version":
		_, err := fmt.Fprintf(stdout, "%s (bonanza)\n", baseName)
		return err
	default:
		return fmt.Errorf("%s: unknown action: %s", baseName, args[0])
	}

	// "get: [...] The payload in the standard input is the raw
	// value for the ServerURL."
	input, err := io.ReadAll(io.LimitReader(stdin, 65536))
	if err != nil {
		return fmt.Errorf("failed to read server URL: %w", err)
	}
	serverURL := strings.TrimSpace(string(input))
	if serverURL == "" {
		return errors.New("no credentials server URL")
	}
	// Server URLs are either URLs (e.g.,
	// "https://index.docker.io/v1/") or names of registries with
	// an optional port number (e.g., "localhost:5000").
	uri := serverURL
	if !strings.Contains(uri, "://") {
		uri = "https://" + uri
	}

	headers, _, err := getCredentials(ctx, uri)
	if err != nil {
		if status.Code(err) == codes.PermissionDenied {
			// Docker clients call the helper for every
			// registry they access. Let them access
			// registries for which no credentials may be
			// obtained anonymously, instead of failing.
			fmt.Fprintf(stderr, "%s: %s\n", baseName, formatError(uri, err))
			return errors.New(dockerCredentialsNotFoundMessage)
		}
		return formatError(uri, err)
	}
	authorization, err := getAuthorization(uri, headers)
	if err != nil {
		return err
	}
	if authorization == "" {
		return errors.New(dockerCredentialsNotFoundMessage)
	}
	scheme, parameters, err := parseAuthorization(authorization)
	if err != nil {
		return err
	}
	if !strings.EqualFold(scheme, "Basic") {
		// The protocol can only express a username and a
		// secret. The reserved username "<token>" denotes an
		// identity token that is to be exchanged at the
		// registry's token service, which is something else
		// than a token that can be sent to the registry as is.
		return fmt.Errorf("the credentials for %#v use the %#v authentication scheme, while Docker credential helpers can only provide \"Basic\" credentials", uri, scheme)
	}
	username, password, err := decodeBasicCredentials(parameters)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(dockerCredentials{
		ServerURL: serverURL,
		Username:  username,
		Secret:    password,
	})
}
