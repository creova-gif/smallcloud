#!/usr/bin/env bash
# Generate the self-signed cert the CP edge serves (and the daemon trusts
# via SSL_CERT_FILE). Idempotent — skips if certs/cp.crt already exists.
#
# Staging-only: a real deployment gets a publicly-trusted cert for the CP
# domain; here the CP lives on a *.localhost name with a private CA.
set -euo pipefail
cd "$(dirname "$0")"

CP_DOMAIN="${CP_DOMAIN:-cp.staging.localhost}"
DAYS="${CERT_DAYS:-825}"   # self-signed: not bound by the 398-day public-CA cap

if [ -f certs/cp.crt ] && [ -f certs/cp.key ]; then
  echo "certs/cp.{crt,key} already exist — delete them to regenerate"
  exit 0
fi

mkdir -p certs
# LibreSSL's `req -newkey ec` writes EXPLICIT curve parameters, which
# Go's x509 parser (Caddy) rejects — generate the key via ecparam so the
# cert carries the named-curve OID (prime256v1) instead.
openssl ecparam -name prime256v1 -genkey -noout -out certs/cp.key
openssl req -x509 -new -key certs/cp.key -out certs/cp.crt -days "$DAYS" \
  -subj "/CN=${CP_DOMAIN}" \
  -addext "subjectAltName=DNS:${CP_DOMAIN}" \
  -addext "basicConstraints=critical,CA:FALSE" \
  -addext "keyUsage=critical,digitalSignature,keyEncipherment" \
  -addext "extendedKeyUsage=serverAuth" >/dev/null 2>&1
chmod 600 certs/cp.key
chmod 644 certs/cp.crt
echo "wrote certs/cp.crt (CN=${CP_DOMAIN}, ${DAYS}d)"
