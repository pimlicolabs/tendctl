#!/bin/sh
# Builds the rpm packages and the repository dnf_package's e2e tests install
# from, into this directory. Rerun it to change them; the output is
# committed, so no host under test needs rpm-build.
#
# It builds in a Rocky Linux 8 container: rpm 4.14 writes v4 headers, which
# every supported host reads (rpm 6 on Fedora reads them, and installs them
# unsigned through dnf). Every package is noarch and unsigned.
#
#   tend-test        1.0-1, 1.0-2 and 1:2.0-1
#   tend-test-lib    provides tend-test-cap
#   tend-test-app    requires tend-test-lib
#   tend-test-needy  requires tend-test
#   tend-test-mta-a and tend-test-mta-b  provide tend-test-mta
#   tend-test-mailer requires tend-test-mta
#   tend-test-slow   its %pre touches /tmp/tend-test-slow.started, then
#                    waits until /tmp/tend-test-slow.release exists, for
#                    120 seconds at most: dnf holds its locks meanwhile
#   tend-test-badpre  requires tend-test-lib; its %pre fails
#   tend-test-badpost requires tend-test-lib; its %post fails
#   tend-test-badup  1.0-1, and 1.0-2 and 1.0-3, which require tend-test-lib
#                    and whose %pre and %post fail
#   tend-test-rival  conflicts with tend-test
#   tend-test-kernel 1.0-1 and 1.0-2, which dnf installs side by side, as it
#                    does kernels
set -eu
cd "$(dirname "$0")"
rm -rf repodata ./*.rpm
docker run --rm -i -v "$PWD:/out" rockylinux/rockylinux:8 sh -eu <<'EOF'
dnf -y -q install rpm-build createrepo_c >/dev/null 2>&1
export SOURCE_DATE_EPOCH=1767225600
spec() { # name epoch version release preamble sections directory
	cat > /tmp/$1-$3-$4.spec <<SPEC
Name: $1
${2:+Epoch: $2}
Version: $3
Release: $4
Summary: tend e2e test package $1
License: MIT
BuildArch: noarch
$5

%description
A package for tend's dnf_package tests.

%install
mkdir -p %{buildroot}/usr/share/${7:-$1}
echo $3-$4 > %{buildroot}/usr/share/${7:-$1}/version

%files
/usr/share/${7:-$1}
${6:-}
SPEC
	rpmbuild -bb --quiet \
		--define '_rpmdir /tmp/rpms' --define '_build_name_fmt %%{NAME}-%%{VERSION}-%%{RELEASE}.%%{ARCH}.rpm' \
		--define '_buildhost tend' --define 'use_source_date_epoch_as_buildtime 1' \
		--define 'clamp_mtime_to_source_date_epoch 1' --define '_binary_payload w9.gzdio' \
		/tmp/$1-$3-$4.spec
}
spec tend-test "" 1.0 1 ""
spec tend-test "" 1.0 2 ""
spec tend-test 1 2.0 1 ""
spec tend-test-lib "" 1.0 1 "Provides: tend-test-cap"
spec tend-test-app "" 1.0 1 "Requires: tend-test-lib"
spec tend-test-needy "" 1.0 1 "Requires: tend-test"
spec tend-test-mta-a "" 1.0 1 "Provides: tend-test-mta"
spec tend-test-mta-b "" 1.0 1 "Provides: tend-test-mta"
spec tend-test-mailer "" 1.0 1 "Requires: tend-test-mta"
spec tend-test-slow "" 1.0 1 "" "
%pre
touch /tmp/tend-test-slow.started
i=0
while [ \$i -lt 1200 ] && [ ! -e /tmp/tend-test-slow.release ]; do sleep 0.1; i=\$((i + 1)); done"
spec tend-test-badpre "" 1.0 1 "Requires: tend-test-lib" "
%pre
exit 1"
spec tend-test-badpost "" 1.0 1 "Requires: tend-test-lib" "
%post
exit 1"
spec tend-test-badup "" 1.0 1 ""
spec tend-test-badup "" 1.0 2 "Requires: tend-test-lib" "
%pre
exit 1"
spec tend-test-badup "" 1.0 3 "Requires: tend-test-lib" "
%post
exit 1"
spec tend-test-rival "" 1.0 1 "Conflicts: tend-test"
for r in 1 2; do
	spec tend-test-kernel "" 1.0 $r "Provides: installonlypkg(kernel)" "" tend-test-kernel-1.0-$r
done
cp /tmp/rpms/*.rpm /out/
createrepo_c --quiet --no-database --revision 1 --set-timestamp-to-revision /out
chown -R "$(stat -c %u:%g /out)" /out
EOF
ls -l ./*.rpm repodata
