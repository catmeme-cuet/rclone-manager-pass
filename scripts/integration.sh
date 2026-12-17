#!/usr/bin/env bash
# 用法：bash scripts/integration.sh IMAGE（本机 Docker 中已加载的镜像）
set -euo pipefail
[[ $# == 1 && -n $1 && $1 != -* ]] || { echo '用法: bash scripts/integration.sh IMAGE' >&2; exit 2; }
script_dir=$(cd "$(dirname "$0")" && pwd)
umask 077
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"

# 只把 CA 公钥证书复制进应用。私钥和 S3 数据都留在本轮临时目录。
mkdir tls
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
  -subj /CN=rcm-ci-ca -addext basicConstraints=critical,CA:TRUE -keyout ca.key -out ca.crt
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -subj /CN=storage -keyout tls/server.key -out server.csr
openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -days 1 -out tls/server.crt \
  -extfile <(printf 'subjectAltName=DNS:storage,IP:127.0.0.1\nextendedKeyUsage=serverAuth\n')
chmod 644 ca.crt
python3 -I -u "$script_dir/integration.py" "$1"
