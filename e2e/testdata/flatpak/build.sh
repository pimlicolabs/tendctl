#!/bin/sh
# Builds the flatpak e2e tests' repository and keys into this directory:
#
#   docker run --rm -v "$PWD:/out" fedora:45 sh /out/build.sh
#
# key.asc signs repo.tar.xz, which holds two signed ostree repositories:
#
# - repo: a runtime, org.tend.Platform//1, and the applications
#   org.tend.Hello (branches stable and beta), org.tend.Other,
#   org.tend.Dash-App and org.tend.Viewer, for x86_64. org.tend.Viewer has
#   an extension, org.tend.Viewer.Plugin//stable, which flatpak installs
#   with it.
# - moved: a copy of repo whose summary redirects to
#   file:///var/tmp/tend-flatpak/repo (xa.redirect-url), as Flathub's
#   redirects https://dl.flathub.org/repo to https://dl.flathub.org/repo/.
#
# other.asc is a second key, which signs nothing. Each run makes new keys.
#
# The build directories are written by hand: flatpak build-init needs an
# installed SDK.
set -eu
dnf install -y -q flatpak gnupg2 xz >/dev/null
work=$(mktemp -d)
cd "$work"
mkdir -m 700 gpg
gpg --homedir gpg --batch --passphrase '' --quick-gen-key test@tend.dev ed25519 sign 0
gpg --homedir gpg --batch --passphrase '' --quick-gen-key other@tend.dev ed25519 sign 0
key=$(gpg --homedir gpg --list-keys --with-colons test@tend.dev | awk -F: '/^fpr/ { print $10; exit }')
gpg --homedir gpg --export --armor test@tend.dev >/out/key.asc
gpg --homedir gpg --export --armor other@tend.dev >/out/other.asc
sign="--gpg-sign=$key --gpg-homedir=gpg"

mkdir -p rt/files/bin
printf '#!/bin/sh\necho platform\n' >rt/files/bin/platform
chmod 755 rt/files/bin/platform
cat >rt/metadata <<M
[Runtime]
name=org.tend.Platform
runtime=org.tend.Platform/x86_64/1
sdk=org.tend.Platform/x86_64/1
M
flatpak build-export $sign --runtime --files=files repo rt 1

for id in org.tend.Hello org.tend.Other org.tend.Dash-App; do
	mkdir -p "$id/files/bin"
	printf '#!/bin/sh\necho %s\n' "$id" >"$id/files/bin/hello"
	chmod 755 "$id/files/bin/hello"
	cat >"$id/metadata" <<M
[Application]
name=$id
runtime=org.tend.Platform/x86_64/1
sdk=org.tend.Platform/x86_64/1
M
	flatpak build-finish --command=hello "$id" >/dev/null
	flatpak build-export $sign repo "$id" stable
done
flatpak build-export $sign repo org.tend.Hello beta

mkdir -p org.tend.Viewer/files/bin
printf '#!/bin/sh\necho org.tend.Viewer\n' >org.tend.Viewer/files/bin/hello
chmod 755 org.tend.Viewer/files/bin/hello
cat >org.tend.Viewer/metadata <<M
[Application]
name=org.tend.Viewer
runtime=org.tend.Platform/x86_64/1
sdk=org.tend.Platform/x86_64/1

[Extension org.tend.Viewer.Plugin]
directory=plugin
autodelete=true
M
flatpak build-finish --command=hello org.tend.Viewer >/dev/null
flatpak build-export $sign repo org.tend.Viewer stable
mkdir -p plugin/files
echo plugin >plugin/files/plugin
cat >plugin/metadata <<M
[Runtime]
name=org.tend.Viewer.Plugin

[ExtensionOf]
ref=app/org.tend.Viewer/x86_64/stable
M
flatpak build-export $sign --runtime --files=files repo plugin stable

flatpak build-update-repo $sign repo
cp -a repo moved
flatpak build-update-repo $sign --redirect-url=file:///var/tmp/tend-flatpak/repo moved
# tmp stays, empty: ostree opens it in a repository it pulls from, and a
# user cannot create it in a root-owned copy.
tar -cJf /out/repo.tar.xz --owner=0 --group=0 --exclude='repo/tmp/*' --exclude=repo/.lock --exclude='moved/tmp/*' --exclude=moved/.lock repo moved
