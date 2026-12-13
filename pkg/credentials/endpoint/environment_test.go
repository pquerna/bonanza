package endpoint_test

import (
	"testing"

	"bonanza.build/pkg/credentials/endpoint"

	runner_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/types/known/emptypb"
)

// buildDirectoryPath creates a template of a path inside the build
// directory of the runner.
func buildDirectoryPath(suffix string, additionalParts ...*runner_pb.StringTemplate_Part) *runner_pb.StringTemplate {
	return &runner_pb.StringTemplate{
		Parts: append(
			[]*runner_pb.StringTemplate_Part{{
				Directive: &runner_pb.StringTemplate_Part_BuildDirectoryAbsolutePath{
					BuildDirectoryAbsolutePath: &emptypb.Empty{},
				},
				Suffix: suffix,
			}},
			additionalParts...,
		),
	}
}

func plain(value string) *runner_pb.StringTemplate {
	return &runner_pb.StringTemplate{Prefix: value}
}

func requireEqualEnvironment(t *testing.T, expected, actual map[string]*runner_pb.StringTemplate) {
	testutil.RequireEqualProto(
		t,
		&runner_pb.RunRequest{EnvironmentVariables: expected},
		&runner_pb.RunRequest{EnvironmentVariables: actual},
	)
}

func TestAddEnvironmentVariables(t *testing.T) {
	t.Run("Empty", func(t *testing.T) {
		// None of the environment variables should contain
		// credentials. They should only make tools use the
		// credential helper.
		environmentVariables := map[string]*runner_pb.StringTemplate{}
		endpoint.AddEnvironmentVariables(environmentVariables, "build")
		requireEqualEnvironment(t, map[string]*runner_pb.StringTemplate{
			"BONANZA_CREDENTIAL_SOCKET": buildDirectoryPath("/build/credentials/socket"),
			"PATH":                      buildDirectoryPath("/build/credentials/bin:/usr/bin:/bin"),
			"GIT_CONFIG_COUNT":          plain("1"),
			"GIT_CONFIG_KEY_0":          plain("credential.helper"),
			"GIT_CONFIG_VALUE_0":        plain("!bonanza_credential_helper git"),
			"DOCKER_CONFIG":             buildDirectoryPath("/build/credentials/docker"),
		}, environmentVariables)
	})

	t.Run("Existing", func(t *testing.T) {
		// The helper should be placed in front of PATH, even if
		// it refers to the input root. Configuration options
		// that the command provides to Git should be kept, and
		// so should its Docker configuration.
		inputRootPart := &runner_pb.StringTemplate_Part{
			Directive: &runner_pb.StringTemplate_Part_BuildDirectoryAbsolutePath{
				BuildDirectoryAbsolutePath: &emptypb.Empty{},
			},
			Suffix: "/build/root/tools",
		}
		environmentVariables := map[string]*runner_pb.StringTemplate{
			"HOME": plain("/home/user"),
			"PATH": {
				Prefix: "/usr/bin:",
				Parts:  []*runner_pb.StringTemplate_Part{inputRootPart},
			},
			"GIT_CONFIG_COUNT":   plain("2"),
			"GIT_CONFIG_KEY_0":   plain("credential.helper"),
			"GIT_CONFIG_VALUE_0": plain("store"),
			"GIT_CONFIG_KEY_1":   plain("http.sslVerify"),
			"GIT_CONFIG_VALUE_1": plain("false"),
			"DOCKER_CONFIG":      plain("/home/user/.docker"),
		}
		endpoint.AddEnvironmentVariables(environmentVariables, "build")
		requireEqualEnvironment(t, map[string]*runner_pb.StringTemplate{
			"HOME":                      plain("/home/user"),
			"BONANZA_CREDENTIAL_SOCKET": buildDirectoryPath("/build/credentials/socket"),
			"PATH":                      buildDirectoryPath("/build/credentials/bin:/usr/bin:", inputRootPart),
			"GIT_CONFIG_COUNT":          plain("3"),
			"GIT_CONFIG_KEY_0":          plain("credential.helper"),
			"GIT_CONFIG_VALUE_0":        plain("store"),
			"GIT_CONFIG_KEY_1":          plain("http.sslVerify"),
			"GIT_CONFIG_VALUE_1":        plain("false"),
			"GIT_CONFIG_KEY_2":          plain("credential.helper"),
			"GIT_CONFIG_VALUE_2":        plain("!bonanza_credential_helper git"),
			"DOCKER_CONFIG":             plain("/home/user/.docker"),
		}, environmentVariables)
	})

	t.Run("MalformedGitConfigCount", func(t *testing.T) {
		// Git refuses to run if GIT_CONFIG_COUNT is malformed.
		// It should be left alone, so that Git reports it.
		environmentVariables := map[string]*runner_pb.StringTemplate{
			"GIT_CONFIG_COUNT": plain("many"),
		}
		endpoint.AddEnvironmentVariables(environmentVariables, "build")
		require.Equal(t, "many", environmentVariables["GIT_CONFIG_COUNT"].Prefix)
		require.NotContains(t, environmentVariables, "GIT_CONFIG_KEY_0")
		require.NotContains(t, environmentVariables, "GIT_CONFIG_VALUE_0")
	})
}
