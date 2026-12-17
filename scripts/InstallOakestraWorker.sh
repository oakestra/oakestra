#!/bin/sh
#
# Installs the Oakestra worker components: Node Engine and Net Manager.
#
#   OAKESTRA_VERSION unset or "main"       latest stable release binaries
#   OAKESTRA_VERSION=alpha                 latest alpha release binaries
#   OAKESTRA_VERSION=v1.2.3|alpha-v1.2.3   release binaries of that tag
#   OAKESTRA_VERSION=<anything else>       a branch: build it from this repository
#
# Building a branch needs a clone of the repository (run the script from inside
# it) and a Go toolchain. If the branch is not the one checked out, the script
# asks whether to switch to it or build the current one. To answer in advance,
# for unattended runs, set OAKESTRA_SWITCH_BRANCH=yes or OAKESTRA_SWITCH_BRANCH=no.

RAW_URL=https://raw.githubusercontent.com/oakestra/oakestra
RELEASE_URL=https://github.com/oakestra/oakestra/releases/download
NET_RELEASE_URL=https://github.com/oakestra/oakestra-net/releases/download

fail() {
    echo "Error: $*" >&2
    exit 1
}

# A tag is alpha-vX.Y.Z or vX.Y.Z, as in the root and cluster startup scripts.
is_tag() {
    echo "$1" | grep -Eq '^(alpha-)?v[0-9]+\.[0-9]+\.[0-9]+$'
}

detect_arch() {
    case "$(uname -m)" in
        x86_64 | amd64) ARCH=amd64 ;;
        aarch64 | arm64) ARCH=arm64 ;;
        *) fail "Unsupported architecture '$(uname -m)'" ;;
    esac
}

# Prints the root of the repository this script belongs to, or the one the
# current directory is in when the script is piped into a shell.
find_repo() {
    for dir in "$(dirname "$0" 2>/dev/null)" "$(pwd)"; do
        root=$(git -C "$dir" rev-parse --show-toplevel 2>/dev/null) || continue
        if [ -d "$root/node_engine" ] && [ -d "$root/net_manager" ]; then
            echo "$root"
            return 0
        fi
    done
    return 1
}

# Decides whether to switch to the requested branch. Sets BRANCH to the branch
# that ends up being built.
select_branch() {
    wanted=$1
    current=$(git -C "$REPO" branch --show-current)
    if [ -z "$current" ]; then
        current="detached at $(git -C "$REPO" rev-parse --short HEAD)"
    fi
    BRANCH=$current

    if [ "$wanted" = "$current" ]; then
        return 0
    fi

    answer=$OAKESTRA_SWITCH_BRANCH
    if [ -z "$answer" ]; then
        # The script may be piped into the shell, so the question goes to the
        # terminal and not to standard input.
        if ! (: < /dev/tty) 2>/dev/null; then
            fail "Branch $wanted is different than the current branch ($current) and there is no terminal to ask on. Set OAKESTRA_SWITCH_BRANCH=yes to switch or OAKESTRA_SWITCH_BRANCH=no to build the current branch."
        fi
        printf 'Branch %s is different than the current branch (%s). [s]witch or use [c]urrent branch? ' "$wanted" "$current" > /dev/tty
        read -r answer < /dev/tty
    fi

    case "$answer" in
        s | S | switch | y | Y | yes)
            if ! git -C "$REPO" rev-parse --verify --quiet "refs/heads/$wanted" > /dev/null; then
                git -C "$REPO" fetch origin "$wanted" ||
                    fail "Branch $wanted exists neither locally nor on origin."
            fi
            git -C "$REPO" checkout "$wanted" ||
                fail "Could not switch to $wanted. Commit or stash your local changes and run the script again."
            BRANCH=$wanted
            ;;
        c | C | current | n | N | no)
            echo "Keeping the current branch ($current)."
            ;;
        *)
            fail "Unrecognised answer '$answer', nothing was installed."
            ;;
    esac
}

install_from_source() {
    REPO=$(find_repo) ||
        fail "'$OAKESTRA_VERSION' is not a release tag, so it is built as a branch, and that needs the repository. Clone https://github.com/oakestra/oakestra and run scripts/InstallOakestraWorker.sh from inside it."
    command -v go > /dev/null 2>&1 ||
        fail "Go is required to build from a branch. Install it from https://go.dev/doc/install"

    select_branch "$OAKESTRA_VERSION"

    version="$(git -C "$REPO" describe --tags --always 2>/dev/null)"
    echo "🛠️  Building Node Engine and Net Manager from branch $BRANCH ($version) for $ARCH"

    (
        cd "$REPO/node_engine" &&
            GOOS=linux GOARCH=$ARCH CGO_ENABLED=0 go build -ldflags="-X 'go_node_engine/cmd.Version=$version'" -o "build/NodeEngine_$ARCH" NodeEngine.go &&
            GOOS=linux GOARCH=$ARCH CGO_ENABLED=0 go build -ldflags="-X 'go_node_engine/cmd.Version=$version'" -o "build/nodeengined_$ARCH" internal/daemon/nodeengined.go &&
            cd build &&
            ./install.sh "$ARCH"
    ) || fail "Failed to build or install the Oakestra Node Engine."

    (
        cd "$REPO/net_manager" &&
            GOOS=linux GOARCH=$ARCH go build -ldflags="-X 'NetManager/cmd.Version=$version'" -o "build/bin/$ARCH-NetManager" NetManager.go &&
            cd build &&
            ./install.sh "$ARCH"
    ) || fail "Failed to build or install the Oakestra Net Manager."
}

# Checks a downloaded archive against the checksums published with the release, before
# anything from it is run. Releases older than the checksum file are installed as they
# are, with a warning. This catches a corrupted or swapped archive; it is no signature:
# the checksums come from the same place as the archives.
verify_checksum() {
    archive=$1
    if [ ! -s "$workdir/SHA256SUMS" ]; then
        echo "Warning: release $tag publishes no checksums, $archive is installed unverified." >&2
        return 0
    fi
    expected=$(awk -v name="$archive" '$2 == name || $2 == "*" name { print $1 }' "$workdir/SHA256SUMS")
    [ -n "$expected" ] || fail "The checksums of release $tag do not list $archive."
    actual=$(sha256sum "$archive" | awk '{ print $1 }')
    [ "$expected" = "$actual" ] ||
        fail "Checksum mismatch for $archive: expected $expected, got $actual. Nothing was installed from it."
}

install_from_release() {
    tag=$1
    is_tag "$tag" || fail "'$tag' is not a release tag."
    echo "🏷️  Installing Oakestra Node Engine and Net Manager version $tag"

    workdir=$(mktemp -d) || fail "Could not create a temporary directory."
    trap 'rm -rf "$workdir"' EXIT

    wget -q -O "$workdir/SHA256SUMS" "$RELEASE_URL/$tag/SHA256SUMS" || rm -f "$workdir/SHA256SUMS"

    (
        mkdir "$workdir/node_engine" && cd "$workdir/node_engine" &&
            wget -c "$RELEASE_URL/$tag/NodeEngine_$ARCH.tar.gz" &&
            verify_checksum "NodeEngine_$ARCH.tar.gz" &&
            tar -xzf "NodeEngine_$ARCH.tar.gz" &&
            chmod +x install.sh &&
            ./install.sh "$ARCH"
    ) || fail "Failed to retrieve or install the Oakestra Node Engine."

    # NetManager is released from this repo since oakestra-net was merged into it.
    # Older versions only have it on the oakestra-net releases, so fall back to those.
    (
        mkdir "$workdir/net_manager" && cd "$workdir/net_manager" || exit 1
        # The checksums cover what this repository released, not the older
        # oakestra-net releases.
        if wget -q -c "$RELEASE_URL/$tag/NetManager_$ARCH.tar.gz"; then
            verify_checksum "NetManager_$ARCH.tar.gz"
        else
            wget -c "$NET_RELEASE_URL/$tag/NetManager_$ARCH.tar.gz"
            echo "Warning: NetManager $tag comes from the oakestra-net releases, which publish no checksums." >&2
        fi
        [ -s "NetManager_$ARCH.tar.gz" ] &&
            tar -xzf "NetManager_$ARCH.tar.gz" &&
            chmod +x install.sh &&
            ./install.sh "$ARCH"
    ) || fail "Failed to retrieve or install the Oakestra Net Manager."
}

detect_arch

case "$OAKESTRA_VERSION" in
    "" | main)
        tag=$(curl -sfL "$RAW_URL/main/version.txt" | tr -d '[:space:]')
        [ -n "$tag" ] || fail "Could not look up the latest stable version."
        install_from_release "$tag"
        ;;
    alpha)
        tag=$(curl -sfL "$RAW_URL/develop/version.txt" | tr -d '[:space:]')
        [ -n "$tag" ] || fail "Could not look up the latest alpha version."
        tag=alpha-$tag
        install_from_release "$tag"
        ;;
    *)
        if is_tag "$OAKESTRA_VERSION"; then
            install_from_release "$OAKESTRA_VERSION"
        else
            install_from_source
        fi
        ;;
esac

echo "✅ Installation complete"
