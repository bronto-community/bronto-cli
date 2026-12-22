#!/bin/sh
# Writes a throwaway CA and a server certificate for the mock LLM into $1 (default /certs):
# ca.pem (give it to the clients), server.pem and server.key (the mock's). The certificate
# names the hostnames the samples use for the mock. Test material only: the key is public
# to everything that mounts the volume.
set -eu
dir="${1:-/certs}"
names="${MOCK_TLS_NAMES:-mock-llm,cli-test-instrument-mock-llm,localhost}"
cd "$dir"
san=""
for n in $(echo "$names" | tr ',' ' '); do san="${san:+$san,}DNS:$n"; done
openssl req -x509 -newkey rsa:2048 -nodes -keyout ca.key -out ca.pem -days 2 \
  -subj "/CN=bronto-cli mock CA" -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" -addext "subjectKeyIdentifier=hash" >/dev/null 2>&1
openssl req -newkey rsa:2048 -nodes -keyout server.key -out server.csr \
  -subj "/CN=mock-llm" >/dev/null 2>&1
printf 'subjectAltName=%s\nbasicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth\nauthorityKeyIdentifier=keyid\nsubjectKeyIdentifier=hash\n' "$san" > ext.cnf
openssl x509 -req -in server.csr -CA ca.pem -CAkey ca.key -CAcreateserial -out server.pem \
  -days 2 -extfile ext.cnf >/dev/null 2>&1
rm -f ca.key server.csr ext.cnf ca.srl
chmod 0644 ca.pem server.pem server.key
echo "wrote $dir/ca.pem, server.pem, server.key for $names"
