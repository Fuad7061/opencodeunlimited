#!/usr/bin/env bash
set -euo pipefail

BASE_URL="${1:-http://127.0.0.1:8080}"
API_KEY="${2:-}"
MODEL="${3:-deepseek-v4.1-flash-free}"

if [ -z "$API_KEY" ]; then
  echo "Usage: $0 <base_url> <api_key> [model]"
  exit 1
fi

echo "==> 1/3 Checking /healthz"
curl -sf "$BASE_URL/healthz" | python3 -m json.tool

echo "==> 2/3 Checking /v1/models"
curl -sf "$BASE_URL/v1/models" -H "Authorization: Bearer $API_KEY" | python3 -c '
import json, sys
d = json.load(sys.stdin).get("data", [])
print(f"Models available: {len(d)}")
for m in d[:10]:
    print(" -", m.get("id"))
'

echo "==> 3/3 Testing chat completion ($MODEL)"
curl -sf "$BASE_URL/v1/chat/completions" \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d "{\"model\":\"$MODEL\",\"stream\":false,\"messages\":[{\"role\":\"user\",\"content\":\"Reply with only 42.\"}]}" \
  | python3 -m json.tool
