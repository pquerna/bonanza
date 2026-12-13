# Copyright 2019 The Bazel Authors. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# WARNING:
# https://github.com/bazelbuild/bazel/issues/17713
# .bzl files in this package (tools/build_defs/repo) are evaluated
# in a Starlark environment without "@_builtins" injection, and must not refer
# to symbols associated with build/workspace .bzl files

"""Code for interacting with git binary to get the file tree checked out at the specified revision.
"""

_GitRepoInfo = provider(
    doc = "Provider to organize precomputed arguments for calling git.",
    fields = {
        "directory": "Working directory path",
        "shallow": "Defines the depth of a fetch. Either empty, --depth=1, or --shallow-since=<>",
        "revision": """Revision to clone, as accepted by "git clone --revision".
Either a commit hash, or the full name of a tag or branch.""",
        "remote": "URL of the git repository to fetch from.",
        "init_submodules": """If True, submodules will be cloned after cloning the
repository at the specified revision.""",
        "recursive_init_submodules": """if True, all submodules will be cloned recursively
after cloning the repository at the specified revision.""",
    },
)

def git_repo(ctx, directory, remove_git_directory = False):
    """ Fetches data from git repository and checks out file tree.

    Called by git_repository or new_git_repository rules.

    Args:
        ctx: Context of the calling rules, for reading the attributes.
        Please refer to the git_repository and new_git_repository rules for the description.
        directory: Directory where to check out the file tree.
        remove_git_directory: Whether to remove the .git directory after
        checking out the file tree.
    Returns:
        The struct with the following fields:
        commit: Actual HEAD commit of the checked out data.
        shallow_since: Actual date and time of the HEAD commit of the checked out data.
    """
    if ctx.attr.shallow_since:
        if ctx.attr.tag:
            fail("shallow_since not allowed if a tag is specified; --depth=1 will be used for tags")
        if ctx.attr.branch:
            fail("shallow_since not allowed if a branch is specified; --depth=1 will be used for branches")

    # Use shallow-since if given
    if ctx.attr.shallow_since:
        shallow = "--shallow-since=%s" % ctx.attr.shallow_since
    else:
        shallow = "--depth=1"

    revision = ""
    if ctx.attr.commit:
        revision = ctx.attr.commit
    elif ctx.attr.tag:
        revision = "refs/tags/" + ctx.attr.tag
    elif ctx.attr.branch:
        revision = "refs/heads/" + ctx.attr.branch

    git_repo = _GitRepoInfo(
        directory = ctx.path(directory),
        shallow = shallow,
        revision = revision,
        remote = str(ctx.attr.remote),
        init_submodules = ctx.attr.init_submodules,
        recursive_init_submodules = ctx.attr.recursive_init_submodules,
    )

    ctx.report_progress("Cloning %s of %s" % (git_repo.revision, git_repo.remote))
    if ctx.attr.verbose:
        print("git.bzl: Cloning %s repository %s using strip_prefix of [%s]" %
              (
                  " (%s)" % shallow if shallow else "",
                  ctx.name,
                  ctx.attr.strip_prefix if ctx.attr.strip_prefix else "None",
              ))

    ctx.delete(git_repo.directory)
    return _clone(ctx, git_repo, remove_git_directory)

# Shell script that clones a repository at a given revision.
#
# This is done using a single command, as opposed to running a separate
# command for each step. Running a command is cached based on the
# contents of the directory it is run in. The .git directory that is
# left behind by cloning contains data that differs between runs
# (timestamps in the index and the reflog, and the identity of the
# user), which would cause any subsequent steps to be rerun every time
# the repository is fetched. Removing the .git directory as part of the
# same command ensures that the resulting directory only depends on the
# contents of the commit that was checked out.
#
# For the same reason, git is run with a HOME directory that is created
# by the script, and the global configuration of the user running the
# command is ignored. Otherwise the checked out file tree could depend
# on the configuration of whichever user runs the command (e.g.,
# core.autocrlf). The system-wide configuration (/etc/gitconfig) is
# still respected, as that is where operators of workers configure
# mirrors, proxies, CA bundles and credential helpers. Configuration
# provided through GIT_CONFIG_COUNT and related environment variables
# is also left untouched.
#
# "git clone --revision" requires Git 2.49 or later. The version of Git
# is checked by this script, as opposed to a separate command, because
# results of commands are cached based on their inputs, which don't
# include the version of Git installed on the worker.
_CLONE_SCRIPT = """
set -eu
directory=$1
remote=$2
revision=$3
shallow=$4
submodules=$5
remove_git_directory=$6

# Only the commit and date of HEAD are written to standard output, so
# that they can be parsed by the caller.
exec 3>&1 1>&2

git_version=$(git version)
case "$git_version" in
"git version "[0-9]*.[0-9]*)
    version=${git_version#git version }
    major=${version%%.*}
    minor=${version#*.}
    minor=${minor%%[!0-9]*}
    ;;
*)
    major=0
    minor=0
    ;;
esac
if [ "$major" -lt 2 ] || { [ "$major" -eq 2 ] && [ "$minor" -lt 49 ]; }; then
    echo "Git 2.49 or later is required, while the worker provides: $git_version" >&2
    exit 1
fi

HOME=$(mktemp -d)
trap 'rm -rf "$HOME"' EXIT
XDG_CONFIG_HOME=$HOME
GIT_CONFIG_GLOBAL=/dev/null
export HOME XDG_CONFIG_HOME GIT_CONFIG_GLOBAL

# "core.fsmonitor=false" disables git from spawning a file system
# monitor which can cause hangs when cloning a lot.
# See https://github.com/bazelbuild/bazel/issues/21438
#
# "protocol.file.allow=always" allows cloning submodules from a local
# directory. It's necessary for Git 2.38.1 and associated backport
# versions.
# See https://github.com/bazelbuild/bazel/issues/17040
git() {
    command git -c core.fsmonitor=false -c protocol.file.allow=always "$@"
}

case "$submodules" in
recursive)
    git clone ${shallow:+"$shallow"} --recurse-submodules --revision="$revision" -- "$remote" "$directory"
    ;;
*)
    git clone ${shallow:+"$shallow"} --revision="$revision" -- "$remote" "$directory"
    ;;
esac
cd "$directory"
if [ "$submodules" = init ]; then
    git submodule update --init --checkout --force
fi

git log -n 1 --pretty=format:%H%n%cd --date=raw >&3
if [ -n "$remove_git_directory" ]; then
    rm -rf .git
fi
"""

def _clone(ctx, git_repo, remove_git_directory):
    submodules = ""
    if git_repo.recursive_init_submodules:
        submodules = "recursive"
    elif git_repo.init_submodules:
        submodules = "init"

    bash_exe = ctx.os.environ["BAZEL_SH"] if "BAZEL_SH" in ctx.os.environ else "bash"
    st = ctx.execute(
        [
            bash_exe,
            "-c",
            _CLONE_SCRIPT,
            "git_repo",
            str(git_repo.directory),
            git_repo.remote,
            git_repo.revision,
            git_repo.shallow,
            submodules,
            "1" if remove_git_directory else "",
        ],
        environment = ctx.os.environ,
    )
    if st.return_code != 0:
        fail("error cloning %s of %s while working with @%s:\n%s" % (
            git_repo.revision,
            git_repo.remote,
            ctx.name,
            st.stderr,
        ))

    lines = st.stdout.split("\n")
    if len(lines) != 2:
        fail("unexpected output while obtaining the HEAD commit of @%s:\n%s" % (ctx.name, st.stdout))
    return struct(commit = lines[0], shallow_since = lines[1])
