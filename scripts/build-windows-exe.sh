#!/bin/sh
# Run from the repository root with the target Go environment and Go command.
set -eu

command -v osslsigncode >/dev/null || {
    echo 'Windows builds require osslsigncode (Ubuntu: apt install osslsigncode).' >&2
    exit 1
}

data_dir=${XDG_DATA_HOME:-"$HOME/.local/share"}/wsl-proxy
identity=$data_dir/signing

# Publish the key and certificate together. Concurrent first builds must use
# the same identity, and a failed OpenSSL run must leave initialization retryable.
ensure_identity() (
    umask 077
    mkdir -p "$data_dir"
    exec 9<"$data_dir"
    flock -x 9
    if [ -d "$identity" ]; then
        return
    fi
    staging=$(mktemp -d "$data_dir/.signing.XXXXXX")
    trap 'rm -rf "$staging"' EXIT
    openssl req -x509 -newkey rsa:3072 -noenc -sha256 -days 3650 \
        -subj '/CN=WSL Proxy Local Development' \
        -addext 'basicConstraints=critical,CA:FALSE' \
        -addext 'keyUsage=critical,digitalSignature' \
        -addext 'extendedKeyUsage=codeSigning' \
        -keyout "$staging/key.pem" -out "$staging/cert.pem"
    mv -T "$staging" "$identity"
)

ensure_identity
mkdir -p bin
work=$(mktemp -d bin/.windows-build.XXXXXX)
trap 'rm -rf "$work"' EXIT

# Stage on the output filesystem so a failed build or signature check leaves
# the previous executable available to callers.
"$@" build -o "$work/unsigned.exe" ./cmd/wsl-proxy-server
osslsigncode sign -h sha256 -certs "$identity/cert.pem" -key "$identity/key.pem" \
    -n 'WSL Proxy' -in "$work/unsigned.exe" -out "$work/signed.exe"
if ! verification=$(osslsigncode verify -CAfile "$identity/cert.pem" -in "$work/signed.exe"); then
    printf '%s\n' "$verification" >&2
    exit 1
fi
chmod --reference="$work/unsigned.exe" "$work/signed.exe"
mv -f "$work/signed.exe" "bin/wsl-proxy-server-$GOARCH.exe"
