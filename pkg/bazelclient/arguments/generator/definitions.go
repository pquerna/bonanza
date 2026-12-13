// Copyright The Bazel Authors. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package main

var enumTypes = map[string][]string{
	"Color": {
		"yes",
		"no",
		"auto",
	},
	"HelpVerbosity": {
		"long",
		"medium",
		"short",
	},
	"LockfileMode": {
		"off",
		"update",
		"refresh",
		"error",
	},
	"MessageFormat": {
		"pretty",
		"json",
	},
	"TestOutput": {
		"summary",
		"errors",
		"all",
		"streamed",
	},
	"QueryOutput": {
		"build",
		"label",
		"label_kind",
		"package",
	},
	"RemoteCacheCompressionCodec": {
		"zstd",
		"minlz",
	},
}

var startupFlags = []flag{
	{
		longName:    "bazelrc",
		description: "The location of the user .bazelrc file containing default values of Bazel options. /dev/null indicates that all further `--bazelrc`s will be ignored, which is useful to disable the search for a user rc file, e.g. in release builds. This option can also be specified multiple times. E.g. with `--bazelrc=x.rc --bazelrc=y.rc --bazelrc=/dev/null --bazelrc=z.rc`, 1) x.rc and y.rc are read. 2) z.rc is ignored due to the prior /dev/null. If unspecified, Bazel uses the first .bazelrc file it finds in the following two locations: the workspace directory, then the user's home directory. Note: command line options will always supersede any option in bazelrc.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "home_rc",
		description: "Whether or not to look for the home bazelrc file at $HOME/.bazelrc.",
		flagType: boolFlagType{
			defaultValue: true,
		},
	},
	{
		longName:    "ignore_all_rc_files",
		description: "Disables all rc files, regardless of the values of other rc-modifying flags, even if these flags come later in the list of startup options.",
		flagType: boolFlagType{
			defaultValue: false,
		},
	},
	{
		longName:    "system_rc",
		description: "Whether or not to look for the system-wide bazelrc.",
		flagType: boolFlagType{
			defaultValue: true,
		},
	},
	{
		longName:    "workspace_rc",
		description: "Whether or not to look for the workspace bazelrc file at $workspace/.bazelrc.",
		flagType: boolFlagType{
			defaultValue: true,
		},
	},
}

var commonFlags = []flag{
	{
		longName:    "browser_url",
		description: "URL at which the Bonanza Browser service is hosted. This causes command line output to contain clickable links to the Bonanza Browser service.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "build_request_id",
		description: "Unique identifier, in UUID format, for the build being run.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "color",
		description: "Use terminal controls to colorize output.",
		flagType: enumFlagType{
			enumType:     "Color",
			defaultValue: "auto",
		},
	},
	{
		longName:    "credential_helper",
		description: "Configures a credential helper conforming to the Credential Helper Specification, in the form [scope=]path, to use for obtaining credentials for connections to the remote cache, remote executor and credential service. The scope is a host name, optionally prefixed with \"*.\" to also match its subdomains. Helpers for a more specific scope take precedence, and a helper without a scope applies to all other endpoints. The path may be absolute, start with %workspace%, or be looked up through $PATH. May be specified multiple times.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "credential_helper_cache_duration",
		description: "How long to cache credentials for if the credential helper doesn't return an expiration time.",
		flagType:    stringFlagType{defaultValue: "30m"},
	},
	{
		longName:    "credential_helper_timeout",
		description: "Configures the timeout for a credential helper. Credential helpers failing to respond within this timeout will fail the invocation.",
		flagType:    stringFlagType{defaultValue: "10s"},
	},
	{
		longName:    "credential_host",
		description: "Name of a host for which credentials are obtained from the credential helper configured for it (see --credential_helper) if it returns any, or otherwise read from the user's .netrc file (located through $NETRC, or at ~/.netrc), and handed to the credential service, which only gives them to workers that its policy permits to receive them. Credentials are never sent to the builder, nor stored. May be provided multiple times. Requires --credential_service.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "credential_service",
		description: "A URI of a bonanza_credential_service endpoint, from which a grant is obtained that the build carries. Workers present the grant to obtain credentials for the hosts they access. The supported schemas are grpc, grpcs (grpc with TLS enabled) and unix (local UNIX sockets).",
		flagType:    stringFlagType{},
	},
	{
		longName:    "enable_platform_specific_config",
		description: "If true, Bazel picks up host-OS-specific config lines from bazelrc files. For example, if the host OS is Linux and you run bazel build, Bazel picks up lines starting with build:linux. Supported OS identifiers are linux, macos, windows, freebsd, and openbsd. Enabling this flag is equivalent to using --config=linux on Linux, --config=windows on Windows, etc.",
		flagType: boolFlagType{
			defaultValue: false,
		},
	},
	{
		longName:    "experimental_remote_cache_compression_codec",
		description: "Specifies the compression codec used for file chunks when --remote_cache_compression is enabled. Valid values are `zstd` (canonical Zstandard) and `minlz` (MinLZ).",
		flagType: enumFlagType{
			enumType:     "RemoteCacheCompressionCodec",
			defaultValue: "zstd",
		},
	},
	{
		longName:    "ignore_dev_dependency",
		description: "If true, Bazel ignores `bazel_dep` and `use_extension` declared as `dev_dependency` in the MODULE.bazel of the root module. Note that, those dev dependencies are always ignored in the MODULE.bazel if it's not the root module regardless of the value of this flag.",
		flagType: boolFlagType{
			defaultValue: false,
		},
	},
	{
		longName:    "invocation_id",
		description: "Unique identifier, in UUID format, for the command being run.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "lockfile_mode",
		description: "Specifies how and whether or not to use the lockfile. Valid values are `update` to use the lockfile and update it if there are changes, `refresh` to additionally refresh mutable information (yanked versions and previously missing modules) from remote registries from time to time, `error` to use the lockfile but throw an error if it's not up-to-date, or `off` to neither read from or write to the lockfile.",
		flagType: enumFlagType{
			enumType:     "LockfileMode",
			defaultValue: "update",
		},
	},
	{
		longName:    "message_format",
		description: "Format in which messages, such as evaluation keys, are displayed. Valid values are `pretty` to display messages using a syntax that is specific to their type where possible (e.g., Starlark values are displayed using Starlark syntax), or `json` to always display them as JSON.",
		flagType: enumFlagType{
			enumType:     "MessageFormat",
			defaultValue: "pretty",
		},
	},
	{
		longName:    "override_module",
		description: "Override a module with a local path in the form of <module name>=<path>. If the given path is an absolute path, it will be used as it is. If the given path is a relative path, it is relative to the current working directory. If the given path starts with '%workspace%, it is relative to the workspace root, which is the output of `bazel info workspace`. If the given path is empty, then remove any previous overrides.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "registry",
		description: "Specifies the registries to use to locate Bazel module dependencies. The order is important: modules will be looked up in earlier registries first, and only fall back to later registries when they're missing from the earlier ones.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "remote_cache",
		description: "A URI of a bonanza_storage_frontend endpoint. The supported schemas are grpc, grpcs (grpc with TLS enabled) and unix (local UNIX sockets). Specify grpc:// or unix: schema to disable TLS.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_cache_compression",
		description: "If enabled, compress the contents of files prior to uploading them to storage using the codec selected by --experimental_remote_cache_compression_codec.",
		flagType: boolFlagType{
			defaultValue: true,
		},
	},
	{
		longName:    "remote_encryption_seed",
		description: "A base64 encoded secret from which the keys that are used to encrypt objects prior to uploading them to storage are derived. A separate key is derived for each kind of object (e.g., files, directories, analysis results). The secret must be at least 16 bytes in size, but 32 random bytes are recommended, which can be generated by running 'head -c 32 /dev/urandom | base64'.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor",
		description: "A URI of a bonanza_scheduler endpoint. The supported schemas are grpc, grpcs (grpc with TLS enabled) and unix (local UNIX sockets). Specify grpc:// or unix: schema to disable TLS.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor_builder_pkix_public_key",
		description: "The PKIX public key of the bonanza_builder processes to which to send builds.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor_client_private_key",
		description: "Path of a file containing an elliptic-curve private key that is used to encrypt build requests that are submitted to bonanza_scheduler.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor_client_certificate_chain",
		description: "Path of a file containing a certificate chain that corresponds to the elliptic-curve private key that is used to encrypt build requests that are submitted to bonanza_scheduler.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor_fetcher_pkix_public_key",
		description: "The PKIX public key of the bonanza_fetcher processes to which to send requests to fetch Bazel module dependencies and files needed by repository rules.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_instance_name",
		description: "Value to pass as instance_name in the remote execution API.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "repo_env",
		description: "Specifies an environment variable to provide to module extensions and repository rules, in the form of <name>=<value>. If only a name is given, the value is taken from the environment of bonanza_bazel. Module extensions and repository rules see these both through getenv() and repository_os.environ, and in the commands they run. No other environment variables are provided.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform",
		description: "Provides the PKIX public key of the workers of a named repo platform, in the form of <name>=<base64 encoded key>. Names of repo platforms consist of letters, digits, underscores and dashes. A repo platform exists if any of the --repo_platform* flags names it, and those without a key have no workers: module extensions and repository rules evaluated on them can read their properties, but cannot run commands. The repo platform named \"default\" is the one that --repo_platform_exec_pkix_public_key and the forms of the other flags without a name apply to. This flag may be provided multiple times. If it is provided multiple times for the same name, the last one wins.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform_env",
		description: "Specifies an environment variable that module extensions and repository rules observe on a single repo platform, in the form of <name>=<variable>=<value>. It takes precedence over a variable provided through --repo_env, which applies to all repo platforms. If only <name>=<variable> is given, the value is taken from the environment of bonanza_bazel. Unlike Bazel, which only has --repo_env, this lets repo platforms differ in variables such as PATH. This flag may be provided multiple times.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform_exec_pkix_public_key",
		description: "The PKIX public key of the workers of the default repo platform that are used to execute commands as part of module extensions and repository rules, in base64 encoded form. If this argument is not provided, module extensions and repository rules cannot run commands on the default repo platform.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "repo_platform_os_arch",
		description: "The name of the architecture of the workers of a repo platform, as announced via repository_os.arch, in the form of [<name>=]<value>. Without a name, it applies to the default repo platform. This should match the value of the \"os.arch\" Java property converted to lower case (e.g., \"aarch64\" for ARM64, \"amd64\" for x86-64, \"x86\" for x86-32). If not provided, reading repository_os.arch fails. This flag may be provided multiple times. If it is provided multiple times for the same repo platform, the last one wins.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform_os_name",
		description: "The name of the operating system of the workers of a repo platform, as announced via repository_os.name, in the form of [<name>=]<value>. Without a name, it applies to the default repo platform. This should match the value of the \"os.name\" Java property converted to lower case (e.g., \"linux\", \"mac os x\", \"windows 10\"). If not provided, reading repository_os.name fails. This flag may be provided multiple times. If it is provided multiple times for the same repo platform, the last one wins.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_strategy",
		description: "Specifies the repo platform on which module extensions and repository rules are evaluated, in the form of [<rule>=]<platform>. <rule> is either the name of a module extension or repository rule (e.g., \"git_repository\"), or its canonical Starlark identifier (e.g., \"@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository\"), which takes precedence over the name. The identifier needs to be the one of the global to which the result of module_extension() or repository_rule() was assigned. Without <rule>, the repo platform applies to everything for which no other value is provided, which is \"default\" if not specified. <platform> is the name of a repo platform that is named by one of the --repo_platform* flags, \"default\" or \"none\". Like Bazel's --strategy, values are split at the first \"=\", this flag may be provided multiple times, and if it is provided multiple times for the same rule, the last one wins. Unlike --strategy, a value without <rule> sets the default: Bazel stores such a value under an empty mnemonic that no action has, and takes its default from a separate flag, --spawn_strategy. Unlike Bazel, in which module extensions and repository rules always observe the host on which Bazel runs, the repo platform \"none\" has no workers and no properties: repository_os.arch and repository_os.name are empty strings, and no environment variables are provided, not even those of --repo_env. On it, and on any other repo platform without a PKIX public key, paths outside the input root don't exist, which() returns None, and running a command, reading or listing such a path, or leaving a symbolic link to it in a repo fails. Results obtained on \"none\" don't depend on any worker.",
		flagType:    stringListFlagType{},
	},
}

var commands = map[string]command{
	"build": {
		ancestor: "common",
		flags: []flag{
			{
				longName:    "aspects",
				description: "Comma-separated list of aspects to be applied to top-level targets. Aspects are specified in the form <bzl-file-label>%<aspect_name>, for example '//tools:my_def.bzl%my_aspect'.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "aspects_parameters",
				description: "Specifies the values of the command-line aspects parameters. Each parameter value is specified via <param_name>=<param_value>, for example 'my_param=my_val'. Parameters apply to all aspects that have a public attr with the same name.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "build_tag_filters",
				description: "Specifies a comma-separated list of tags. Each tag can be optionally preceded with '-' to specify excluded tags. Only those targets will be built that contain at least one included tag and do not contain any excluded tags.",
				flagType:    stringFlagType{},
			},
			{
				longName:    "experimental_download_dir",
				description: "Write selected output files to a new directory using repository-relative paths.",
				flagType:    stringFlagType{},
			},
			{
				longName:    "experimental_omit_build_outcomes",
				description: "Skip generating the evaluation graph for the Bonanza Browser. Build failures still include a stack trace.",
				flagType:    boolFlagType{},
			},
			{
				longName:    "extra_default_output_groups",
				description: "A list of comma-separated output group names to treat as part of the default set of output groups. Unlike --output_groups=+foo, which is always built, an extra default output group is only built when the default set is: it is omitted if --output_groups contains an unprefixed group, and can be removed with --output_groups=-foo. No error is reported if they are absent from a top-level target or aspect.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "host_platform",
				description: "The label of a platform rule that describes the host system. If --platforms is not provided, it is also used as the target platform.",
				flagType: stringFlagType{
					defaultValue: "@platforms//host",
				},
			},
			{
				longName:    "incompatible_fail_on_unknown_output_groups",
				description: "If true, building explicitly requested output groups that are not present on any top-level target or aspect fails the build.",
				flagType: boolFlagType{
					defaultValue: false,
				},
			},
			{
				longName:    "keep_going",
				shortName:   "k",
				description: "Continue as much as possible after an error. While the target that failed and those that depend on it cannot be analyzed, other prerequisites of these targets can be.",
				flagType: boolFlagType{
					defaultValue: false,
				},
			},
			{
				longName:    "output_groups",
				description: "A list of comma-separated output group names, each of which optionally prefixed by a + or a -. A group prefixed by + is added to the default set of output groups, while a group prefixed by - is removed from the default set. If at least one group is not prefixed, the default set of output groups is omitted.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "platforms",
				description: "The labels of the platform rules describing the target platforms for the current command.",
				flagType:    stringFlagType{},
			},
		},
		takesArguments: true,
	},
	"clean": {
		ancestor: "build",
	},
	"help": {
		ancestor: "common",
		flags: []flag{
			{
				longName:    "help_verbosity",
				description: "Select the verbosity of the help command.",
				flagType: enumFlagType{
					enumType:     "HelpVerbosity",
					defaultValue: "medium",
				},
			},
			{
				longName:    "long",
				shortName:   "l",
				description: "Show full description of each option, instead of just its name.",
				flagType: expansionFlagType{
					expandsTo: []string{
						"--help_verbosity=long",
					},
				},
			},
			{
				longName:    "short",
				description: "Show only the names of the options, not their types or meanings.",
				flagType: expansionFlagType{
					expandsTo: []string{
						"--help_verbosity=short",
					},
				},
			},
		},
		takesArguments: true,
	},
	"info": {
		ancestor: "build",
		flags: []flag{
			{
				longName:    "show_make_env",
				description: "Include the \"Make\" environment in the output.",
				flagType:    boolFlagType{},
			},
		},
		takesArguments: true,
	},
	"license": {
		ancestor: "common",
	},
	"query": {
		ancestor: "common",
		flags: []flag{
			{
				longName:    "implicit_deps",
				description: "If enabled, implicit dependencies will be included in the dependency graph over which the query operates. An implicit dependency is one that is not explicitly specified in the BUILD file but added by Bazel.",
				flagType: boolFlagType{
					defaultValue: true,
				},
			},
			{
				longName:    "output",
				description: "The format in which the query results should be printed. Allowed values for query are: build, label, label_kind and package.",
				flagType: enumFlagType{
					enumType:     "QueryOutput",
					defaultValue: "label",
				},
			},
		},
		takesArguments: true,
	},
	"run": {
		ancestor: "build",
		flags: []flag{
			{
				longName:    "run_under",
				description: "Prefix to insert before the executables for the 'test' and 'run' commands. If the value is 'foo -bar', and the execution command line is 'test_binary -baz', then the final command line is 'foo -bar test_binary -baz'.This can also be a label to an executable target. Some examples are: 'valgrind', 'strace', 'strace -c', 'valgrind --quiet --num-callers=20', '//package:target', '//package:target --options'.",
				flagType:    stringFlagType{},
			},
		},
		takesArguments: true,
	},
	"test": {
		ancestor: "build",
		flags: []flag{
			{
				longName:    "test_env",
				description: "Pass NAME=VALUE or inherit NAME from the client environment for each test. May be repeated.",
				flagType:    stringListFlagType{},
			}, {
				longName:    "test_arg",
				description: "Pass an argument to each test executable. May be repeated.",
				flagType:    stringListFlagType{},
			}, {
				longName:    "test_output",
				description: "Specifies desired output mode. Valid values are 'summary' to output only test status summary, 'errors' to also print test logs for failed tests, 'all' to print logs for all tests and 'streamed' to output logs for all tests in real time.",
				flagType: enumFlagType{
					enumType:     "TestOutput",
					defaultValue: "summary",
				},
			},
		},
		takesArguments: true,
	},
	"version": {
		ancestor: "common",
		flags: []flag{
			{
				longName:    "gnu_format",
				description: "If set, write the version to stdout using the conventions described in the GNU standards.",
				flagType:    boolFlagType{},
			},
		},
	},
}
