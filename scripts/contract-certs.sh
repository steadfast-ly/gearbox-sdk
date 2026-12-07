#!/usr/bin/env bash
# Generate the CA and server certificate the local contract stack uses.
#
# The extensions are not decoration: Python's ssl (OpenSSL >= 3.5) enforces
# RFC 5280 and refuses a chain whose CA has no keyUsage or whose leaf has no
# Authority Key Identifier. Go's crypto/x509 enforces neither, so a chain that
# only works for Go is not enough.
set -euo pipefail

dir="${1:?usage: contract-certs.sh <output-dir>}"
mkdir -p "$dir"

openssl req -x509 -newkey rsa:2048 -nodes -days 2 \
    -keyout "$dir/ca.key" -out "$dir/ca.pem" \
    -subj "/CN=gearbox-contract-ca" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -addext "subjectKeyIdentifier=hash" \
    -addext "authorityKeyIdentifier=keyid:always" >/dev/null 2>&1

openssl req -newkey rsa:2048 -nodes \
    -keyout "$dir/server.key" -out "$dir/server.csr" \
    -subj "/CN=localhost" >/dev/null 2>&1

cat > "$dir/server.ext" <<'EOF'
subjectAltName=IP:127.0.0.1,DNS:localhost
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid:always
EOF

openssl x509 -req -days 2 \
    -in "$dir/server.csr" \
    -CA "$dir/ca.pem" -CAkey "$dir/ca.key" -CAcreateserial \
    -out "$dir/server.pem" -extfile "$dir/server.ext" >/dev/null 2>&1
