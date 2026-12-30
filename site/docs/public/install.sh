#!/bin/sh
# Install tend on Linux or macOS, or fetch a matching agent for another platform.
set -eu

fail() {
    echo "tend: $*" >&2
    exit 1
}

main() {
    releases=https://github.com/pimlicolabs/tendctl/releases
    if [ "$#" = 0 ]; then
        case $(uname -s) in
            Linux) os=linux ;;
            Darwin) os=darwin ;;
            *) fail "The installer supports Linux and macOS. See https://tendctl.dev/docs/install/" ;;
        esac
        case $(uname -m) in
            x86_64|amd64) arch=amd64 ;;
            aarch64|arm64) arch=arm64 ;;
            *) fail "No $os release for $(uname -m). See https://tendctl.dev/docs/install/#build-from-source" ;;
        esac
        # A shell running under Rosetta reports x86_64 on Apple silicon.
        if [ "$os/$arch" = darwin/amd64 ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null)" = 1 ]; then
            arch=arm64
        fi
        version=${TEND_VERSION:-latest}
        dir=${TEND_INSTALL_DIR:-"$HOME/.local/bin"}
        name=tend
    elif [ "$#" = 2 ] && [ "$1" = --agent ]; then
        case $2 in
            linux/amd64|linux/arm64|darwin/amd64|darwin/arm64) os=${2%/*}; arch=${2#*/} ;;
            *) fail "Expected linux/amd64, linux/arm64, darwin/amd64 or darwin/arm64 after --agent" ;;
        esac
        version=$(tend --version) || fail "Install tend and add it to PATH first"
        version=${version#tend version }
        dir=.
        name=tend-$os-$arch
    else
        fail "Usage: sh install.sh [--agent os/arch]"
    fi

    if [ "$version" = latest ]; then
        url=$releases/latest/download
    elif printf '%s\n' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
        url=$releases/download/$version
    else
        fail "Expected a release tag like v0.5.0, got '$version'. For a development build, build the agent from the same source."
    fi

    mkdir -p "$dir"
    dest=$dir/$name
    if [ -d "$dest" ] || [ -L "$dest" ]; then
        fail "Refusing to replace a directory or symlink at $dest"
    fi
    # Stage beside the destination so the last rename also works across mounts.
    tmp=$(mktemp -d "$dir/.tend.XXXXXXXX")
    trap 'rm -rf "$tmp"' EXIT
    trap 'exit 1' HUP INT TERM
    asset=tend-$os-$arch
    echo "Downloading $asset ($version)"
    curl -qfsSL --proto '=https' -o "$tmp/$asset.sha256" "$url/$asset.sha256"
    curl -qfsSL --proto '=https' -o "$tmp/$asset" "$url/$asset"

    expected=$(awk -v file="$asset" '$2 == file {print $1}' "$tmp/$asset.sha256")
    if command -v sha256sum >/dev/null; then
        actual=$(sha256sum < "$tmp/$asset")
    else
        actual=$(shasum -a 256 < "$tmp/$asset")
    fi
    [ "${actual%% *}" = "$expected" ] || fail "SHA-256 check failed for $asset"

    chmod 755 "$tmp/$asset"
    mv -f "$tmp/$asset" "$dest"
    echo "Installed $dest"
    if [ "$name" = tend ]; then
        if [ "$(command -v tend || true)" != "$dest" ]; then
            echo "To use this copy of tend, put $dir first on PATH:"
            printf "  export PATH=\"%s:\$PATH\"\n" "$dir"
        fi
        echo "Next: tend --version"
    else
        echo "Use --agent-binary $os/$arch=$dest"
    fi
}

# Read the whole function before doing anything when piped to sh.
main "$@"
