# Credentials for commands

Builds can carry a grant of `bonanza_credential_service`, which
`bonanza_fetcher` uses to obtain credentials for the files it downloads.
Commands that are run by `bonanza_worker` can obtain credentials the
same way, so that tools such as Git can access private hosts. The
credentials themselves are never placed in the command's arguments,
environment variables or input root, nor are they stored.

## How a command obtains credentials

An action that is sent to a worker (`executewithstorage.Action`) may
carry the grant of the build, together with the names of the hosts that
its command may obtain credentials for. Both are only part of the
encrypted request. They are not stored, and they are not part of the
key of any cached result.

For such an action, the worker creates a directory named `credentials`
in the build directory of the command, next to the input root. It only
exists while the command runs:

| Path | Purpose |
|---|---|
| `credentials/socket` | UNIX socket on which the worker serves `bonanza.credentials.CommandCredentials`. |
| `credentials/bin/bonanza_credential_helper` | Symbolic link to the credential helper. |
| `credentials/bin/docker-credential-bonanza` | The same helper, under the name Docker clients expect. |
| `credentials/docker/config.json` | `{"credsStore": "bonanza"}`. |

The helper asks the worker for the credentials of a URL. If the host of
the URL is not one that the action lists, the worker refuses the
request without contacting the credential service. Otherwise, it calls
`GetCredentials(grant, url)` on the credential service, to which it
identifies itself as a worker. The host policies of the credential
service decide whether the build may obtain credentials for the host,
and whether workers may receive them.

Host names are compared case insensitively, and without the port
number.

The names of all hosts that a command requested credentials for,
including those that were refused, are reported in lower case in the
result of the command (`requested_credential_hosts`). A command that
requests credentials for more than 1000 hosts is not served any
further, and fails, so that the list is never incomplete.

## Environment variables

The worker sets the following environment variables for commands of
actions that carry a grant, and for no other commands:

| Variable | Value |
|---|---|
| `BONANZA_CREDENTIAL_SOCKET` | Path of the socket. |
| `PATH` | `credentials/bin` is placed in front. |
| `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>`, `GIT_CONFIG_VALUE_<n>` | `credential.helper` is set to `!bonanza_credential_helper git`. Options that the command already provides this way are kept. |
| `DOCKER_CONFIG` | `credentials/docker`, unless the command sets it. |

## Protocols of bonanza_credential_helper

- **Bazel**: `bonanza_credential_helper get` implements the
  [Credential Helper Specification](https://github.com/EngFlow/credential-helper-spec).
  It reads `{"uri": ...}` and writes `{"headers": ..., "expires": ...}`.
  A host for which no credentials may be obtained is an error.
- **Git**: `bonanza_credential_helper git get` implements the protocol of
  [gitcredentials(7)](https://git-scm.com/docs/gitcredentials). `Basic`
  credentials are provided as `username` and `password`. Credentials
  using any other authentication scheme, such as `Bearer`, are provided
  as `authtype` and `credential`. This requires Git 2.46 or later, which
  announces the `authtype` capability. With older versions the helper
  fails with a message stating so. `store` and `erase` are ignored.
- **Docker**: `docker-credential-bonanza get` implements the protocol of
  [docker-credential-helpers](https://github.com/docker/docker-credential-helpers).
  It reads a server URL or registry name, and writes `ServerURL`,
  `Username` and `Secret`. A registry for which no credentials may be
  obtained is reported as having no credentials, so that it is accessed
  anonymously. `store` and `erase` are ignored.

## Differences with Bazel, Git and Docker

- Unlike Bazel, whose `--credential_helper` only applies to requests
  that Bazel sends itself (downloads, remote caching and remote
  execution), commands get to use the helper. With Bazel, commands of
  repository rules run on the user's system, where Git and Docker use
  whichever credentials they find.
- Unlike a credential helper that a user adds to Git's configuration,
  this one cannot be placed in front of others. Git consults the
  helpers listed in its configuration files first.
- Unlike other Git credential helpers, this one doesn't provide
  credentials for every host it knows. Requests for hosts that the
  action doesn't list are refused. Git then continues as if the helper
  doesn't exist, and fails if it cannot prompt for a password. Hosts
  are matched in full, ignoring case and the port number.
- Unlike other Docker credential helpers, `docker-credential-bonanza`
  can only provide `Basic` credentials. Docker's protocol has no way of
  expressing a token that is sent to a registry as is. Identity tokens
  (the username `<token>`) are not provided.
- Unlike Docker, which reads `$DOCKER_CONFIG/config.json` in the
  process that needs credentials, tools that read it elsewhere don't
  see the worker's file. For example, rules_oci reads it through the
  repository context, using the environment of the client. It does run
  `docker-credential-bonanza` in a command, so it works if the user's
  own `config.json` sets `credsStore` to `bonanza`.

## Configuring the worker

`bonanza_worker` needs `credential_service_grpc_client` to be set, and
the runner needs `credential_helper_path`: the path of
`bonanza_credential_helper` as seen by commands. The demo deployment
sets both.

## Limitations

- Paths of UNIX sockets are limited in length, so the path at which
  the build directories are mounted should not exceed 47 bytes.
- If the runner chroots into the input root, commands cannot access
  the socket.

### Commands need to be isolated from each other

The endpoint is only as private as the build directory of the command.
Any process that can reach the socket can obtain the credentials that
the command may obtain.

On runners that run every command as the same user, without placing
them in separate namespaces, a command can find the build directory of
another command that runs on the worker at the same time (e.g., through
`/proc`), connect to its socket, and obtain credentials for the hosts
that the other build permits. Handing commands a token to present to
the worker would not help, as such a process can read it from
`/proc/<pid>/environ` just the same. File permissions don't help
either: the virtual file system reports all files in build directories
as accessible to the user that runs commands.

Therefore:

- Only set `credential_helper_path` on pools of workers that isolate
  commands from each other, by running each command as a separate user
  or in its own mount and user namespaces.
- Restrict credentials to those pools using the host policies of the
  credential service, which decide which workers may receive
  credentials for a host (e.g., based on a `role` claim).

A future improvement is to let the worker check the peer of each
connection (`SO_PEERCRED`) against the process tree of the command.
