#!/usr/bin/env bash
# 在 rockylinux 容器里构建一个已签名的 RPM 与公钥，供 RPMKEYS 集成测试使用。
# 产物：deploy/e2e/rpm-fixture/*.rpm 与 RPM-GPG-KEY-manage-e2e
set -euo pipefail
cd "$(dirname "$0")/../.."

mkdir -p deploy/e2e/rpm-fixture
rm -f deploy/e2e/rpm-fixture/*.rpm deploy/e2e/rpm-fixture/RPM-GPG-KEY-*

docker compose -f deploy/e2e/compose.yaml run --rm --entrypoint bash rpm-tools -c '
set -euo pipefail
dnf -y install rpm-build rpm-sign gnupg2 >/dev/null
export GNUPGHOME=$(mktemp -d)
chmod 700 "$GNUPGHOME"
gpg --batch --passphrase "" --quick-generate-key "Manage E2E <e2e@example.com>" rsa2048 sign 1d
gpg --armor --export "Manage E2E" > /fixture/RPM-GPG-KEY-manage-e2e

mkdir -p /root/rpmbuild/{SPECS,SOURCES,BUILD,RPMS,SRPMS}
cat > /root/rpmbuild/SPECS/manage-e2e.spec <<"SPEC"
Name: manage-e2e
Version: 1.0
Release: 1
Summary: manage-service E2E fixture
License: MIT
BuildArch: noarch
%description
Fixture package used by manage-service integration tests.
%install
mkdir -p %{buildroot}/usr/share/manage-e2e
echo "manage-e2e" > %{buildroot}/usr/share/manage-e2e/README
%files
/usr/share/manage-e2e/README
SPEC

rpmbuild -bb /root/rpmbuild/SPECS/manage-e2e.spec >/dev/null
rpm --addsign \
  --define "%_signature gpg" \
  --define "%_gpg_name Manage E2E" \
  --define "%_gpg_path $GNUPGHOME" \
  /root/rpmbuild/RPMS/noarch/manage-e2e-*.rpm
cp /root/rpmbuild/RPMS/noarch/manage-e2e-*.rpm /fixture/
'

echo "rpm fixture ready:"
ls -l deploy/e2e/rpm-fixture