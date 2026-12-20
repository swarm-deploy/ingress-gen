#!/usr/bin/env bash
set -euo pipefail

dir=${1:?Usage: cert.sh DIRECTORY VERSION SERIAL}
version=${2:?Specify a version such as a or b}
serial=${3:?Specify a serial such as 101}
umask 077
mkdir -p -- "$dir"
if [[ ! -s "$dir/ca.pem" ]]; then
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc \
        -days 2 -subj '/CN=ingress-gen example CA' \
        -keyout "$dir/ca-key.pem" -out "$dir/ca.pem" 2>/dev/null
fi
printf 'subjectAltName=DNS:example.org,DNS:www.example.org,DNS:api.example.org,DNS:gate.example.org,DNS:internal.example.org,DNS:*.internal.example.org\nextendedKeyUsage=serverAuth\n' > "$dir/san.cnf"
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc \
    -subj '/CN=example.org' -keyout "$dir/$version-key.pem" -out "$dir/$version.csr" 2>/dev/null
openssl x509 -req -in "$dir/$version.csr" -CA "$dir/ca.pem" -CAkey "$dir/ca-key.pem" \
    -set_serial "$serial" -extfile "$dir/san.cnf" -days 1 -out "$dir/$version-leaf.pem" 2>/dev/null
cat "$dir/$version-leaf.pem" "$dir/$version-key.pem" > "$dir/$version.pem"
