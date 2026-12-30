#!/bin/sh
# Install the Linux CLI, or fetch the matching Linux agent for an existing CLI.
set -eu

fail() {
    echo "tend: $*" >&2
    exit 1
}

main() {
    releases=https://github.com/pimlicolabs/tendctl/releases
    if [ "$#" = 0 ]; then
        case $(uname -s) in
            Linux) ;;
            Darwin) fail "On a Mac, run: brew install pimlicolabs/tap/tend" ;;
            *) fail "The installer supports Linux. See https://tendctl.dev/docs/install/" ;;
        esac
        case $(uname -m) in
            x86_64|amd64) arch=amd64 ;;
            aarch64|arm64) arch=arm64 ;;
            *) fail "No Linux release for $(uname -m). See https://tendctl.dev/docs/install/#build-from-source" ;;
        esac
        version=${TEND_VERSION:-latest}
        dir=${TEND_INSTALL_DIR:-"$HOME/.local/bin"}
        name=tend
    elif [ "$#" = 2 ] && [ "$1" = --agent ]; then
        case $2 in
            linux/amd64|linux/arm64) arch=${2#linux/} ;;
            *) fail "Expected linux/amd64 or linux/arm64 after --agent" ;;
        esac
        version=$(tend --version) || fail "Install tend and add it to PATH first"
        version=${version#tend version }
        dir=.
        name=tend-linux-$arch
    else
        fail "Usage: sh install.sh [--agent linux/amd64|linux/arm64]"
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
    asset=tend-linux-$arch
    echo "Downloading $asset ($version)"
    curl -qfsSL --proto '=https' -o "$tmp/SHA256SUMS" "$url/SHA256SUMS"
    curl -qfsSL --proto '=https' -o "$tmp/$asset" "$url/$asset"

    expected=$(awk -v file="$asset" '$2 == file {print $1}' "$tmp/SHA256SUMS")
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
        echo "Use --agent-binary linux/$arch=$dest"
    fi
}

# Read the whole function before doing anything when piped to sh.
main "$@"
