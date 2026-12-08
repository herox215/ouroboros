#!/usr/bin/env bash
# End-to-end Docker smoke test for Ouroboros:
# Builds the multi-stage image, verifies non-root user + tools + fail-closed
# bootstrap validation, boots via Docker Compose in Web-UI Setup Mode, waits for
# HEALTHCHECK ("ouro status --check") to turn healthy, logs into /login, adds an
# OpenAI-compatible provider + model live via Web-UI APIs, runs a chat turn, and
# recreates the container without OURO_WEB_PASSWORD to verify /data persistence.
set -euo pipefail

ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
IMAGE=${OURO_E2E_IMAGE:-ouroboros:e2e-test}
PROJECT=${OURO_E2E_PROJECT:-ouro-e2e-$$}
WEB_PORT=${OURO_E2E_PORT:-41390}
TMP=$(mktemp -d)

cleanup() {
	if [ -f "$TMP/docker-compose.e2e.yml" ]; then
		docker compose -p "$PROJECT" \
			--project-directory "$ROOT" \
			--env-file "$TMP/.env" \
			-f "$ROOT/docker-compose.yml" \
			-f "$TMP/docker-compose.e2e.yml" \
			down -v --remove-orphans >/dev/null 2>&1 || true
	fi
	rm -rf "$TMP"
}
trap cleanup EXIT

echo "==> Building $IMAGE"
docker build -t "$IMAGE" "$ROOT"

echo "==> Checking non-root user and runtime tools"
docker run --rm --entrypoint /bin/sh "$IMAGE" -c '
	set -e
	test "$(id -u)" = "1000"
	test "$(id -g)" = "1000"
	for cmd in ouro bash bwrap git ssh curl jq rg ps; do
		command -v "$cmd" >/dev/null || { echo "missing tool: $cmd" >&2; exit 1; }
	done
'

echo "==> Checking fail-closed bootstrap validation"
if docker run --rm -e OURO_WEB_ENABLED=true -e OURO_WEB_USER=admin "$IMAGE" >"$TMP/fail1" 2>&1; then
	echo "expected missing password to fail" >&2
	exit 1
fi
grep -q "web UI requires a password" "$TMP/fail1"

if docker run --rm -e OURO_WEB_ENABLED=true -e OURO_WEB_USER=admin -e OURO_WEB_PASSWORD=short "$IMAGE" >"$TMP/fail2" 2>&1; then
	echo "expected short password to fail" >&2
	exit 1
fi
grep -q "at least 8 characters" "$TMP/fail2"

if docker run --rm -e OURO_WEB_ENABLED=true -e OURO_WEB_PASSWORD=valid-password-123 "$IMAGE" >"$TMP/fail3" 2>&1; then
	echo "expected missing user to fail" >&2
	exit 1
fi
grep -q "OURO_WEB_USER is required" "$TMP/fail3"

cat >"$TMP/mock_llm.py" <<'PY'
import json
from http.server import BaseHTTPRequestHandler, HTTPServer

class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass
    def do_GET(self):
        if self.path.endswith("/models"):
            body = json.dumps({"object": "list", "data": [{"id": "e2e-gpt-4o", "object": "model"}, {"id": "e2e-mini", "object": "model"}]}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_response(404)
        self.end_headers()
    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        payload = json.loads(self.rfile.read(length) or b"{}")
        model = payload.get("model", "e2e-gpt-4o")
        msgs = payload.get("messages", [])
        last_user = next((m.get("content", "") for m in reversed(msgs) if m.get("role") == "user"), "")
        reply_text = f"[{model}] echo: {last_user}"
        if payload.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            chunk = {"id": "chatcmpl-1", "object": "chat.completion.chunk", "choices": [{"index": 0, "delta": {"role": "assistant", "content": reply_text}, "finish_reason": None}]}
            done_chunk = {"id": "chatcmpl-1", "object": "chat.completion.chunk", "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}
            self.wfile.write(f"data: {json.dumps(chunk)}\n\ndata: {json.dumps(done_chunk)}\n\ndata: [DONE]\n\n".encode())
            return
        body = json.dumps({
            "id": "chatcmpl-1",
            "object": "chat.completion",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": reply_text}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
        }).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

HTTPServer(("0.0.0.0", 18089), Handler).serve_forever()
PY
chmod 0644 "$TMP/mock_llm.py"

cat >"$TMP/docker-compose.e2e.yml" <<YML
services:
  ouroboros:
    image: $IMAGE
    container_name: ${PROJECT}-ouroboros
    ports: !override
      - "127.0.0.1:${WEB_PORT}:41340"
  mock-llm:
    image: python:3.12-slim
    command: ["python3", "/mock_llm.py"]
    volumes:
      - ${TMP}/mock_llm.py:/mock_llm.py:ro,Z
YML

cat >"$TMP/.env" <<'ENV'
OURO_NAME=ouro-docker-e2e
OURO_WEB_ENABLED=true
OURO_WEB_PORT=41340
OURO_WEB_USER=admin
OURO_WEB_PASSWORD=e2e-strong-password-2026
OURO_SANDBOX=container
ENV

compose() {
	docker compose -p "$PROJECT" \
		--project-directory "$ROOT" \
		--env-file "$TMP/.env" \
		-f "$ROOT/docker-compose.yml" \
		-f "$TMP/docker-compose.e2e.yml" \
		"$@"
}

wait_healthy() {
	local cid=$1
	for i in $(seq 1 45); do
		local st
		st=$(docker inspect --format='{{.State.Health.Status}}' "$cid")
		if [ "$st" = "healthy" ]; then
			return 0
		fi
		sleep 1
	done
	docker logs "$cid" >&2
	echo "container $cid did not become healthy" >&2
	return 1
}

echo "==> Starting Compose stack in Web-UI Setup Mode"
compose up -d
CID=$(compose ps -q ouroboros)
wait_healthy "$CID"

docker logs "$CID" 2>&1 | grep -q "sandbox: container mode active"
docker logs "$CID" 2>&1 | grep -q "web setup (no LLM configured yet)"

docker exec "$CID" sh -c '
	jq -e ".web.password | startswith(\"argon2id\$v=19\$\")" /data/config.json >/dev/null
	! grep -q "e2e-strong-password-2026" /data/config.json
	jq -e ".plugins.off == [\"browser\",\"computer\",\"desktop\",\"update\"]" /data/config.json >/dev/null
	touch /workspaces/e2e-probe && rm /workspaces/e2e-probe
'

echo "==> Verifying Web-UI login, provider setup, and live chat on port $WEB_PORT"
WEB_PORT="$WEB_PORT" python3 - <<'PY'
import http.cookiejar, json, os, time, urllib.error, urllib.parse, urllib.request

base = f"http://127.0.0.1:{os.environ['WEB_PORT']}"
jar = http.cookiejar.CookieJar()

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar), NoRedirect)

def req(method, path, data=None, headers=None):
    hdrs = {"Origin": base}
    if headers:
        hdrs.update(headers)
    r = urllib.request.Request(base + path, data=data, headers=hdrs, method=method)
    try:
        resp = opener.open(r, timeout=10)
        return resp.status, resp.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()

code, _ = req("GET", "/")
assert code == 303, f"expected 303 redirect to /login, got {code}"

bad = urllib.parse.urlencode({"user": "admin", "password": "wrong-password"}).encode()
code, _ = req("POST", "/login", bad, {"Content-Type": "application/x-www-form-urlencoded"})
assert code == 401, f"expected 401 on wrong password, got {code}"

good = urllib.parse.urlencode({"user": "admin", "password": "e2e-strong-password-2026"}).encode()
code, _ = req("POST", "/login", good, {"Content-Type": "application/x-www-form-urlencoded"})
assert code == 303, f"expected 303 on valid login, got {code}"

def api_post(path, obj):
    return req("POST", path, json.dumps(obj).encode(), {"Content-Type": "application/json", "X-Ouro-Web": "1"})

code, body = api_post("/api/send", {"text": "hello before provider"})
assert code == 409 and "no LLM provider and model are configured yet" in body, (code, body)

code, body = api_post("/api/login/start", {"provider": "openai"})
assert code == 200, (code, body)
login_id = json.loads(body)["id"]

access_id = ""
for _ in range(20):
    code, body = api_post("/api/login/step", {"id": login_id})
    assert code == 200, (code, body)
    step = json.loads(body)
    if step["kind"] == "ask":
        ans = "sk-e2e-docker" if "key" in step["question"]["title"].lower() else "http://mock-llm:18089/v1"
        c2, b2 = api_post("/api/login/answer", {"id": login_id, "answer": ans})
        assert c2 == 200, (c2, b2)
    elif step["kind"] == "done":
        access_id = step["access"]["id"]
        break
    elif step["kind"] == "failed":
        raise RuntimeError(f"provider login failed: {step}")
assert access_id

code, body = api_post("/api/llm", {"scope": "owner", "access": access_id, "model": "e2e-gpt-4o"})
assert code == 200, (code, body)

assert api_post("/api/open", {})[0] == 200
assert api_post("/api/send", {"text": "hello from docker e2e"})[0] == 200

for _ in range(40):
    code, body = api_post("/api/open", {})
    snap = json.loads(body)
    if any("[e2e-gpt-4o] echo: hello from docker e2e" in ev.get("text", "") for ev in snap.get("events", [])):
        break
    time.sleep(0.25)
else:
    raise RuntimeError(f"assistant reply did not arrive: {body}")
PY

docker exec "$CID" ouro status --check | grep -q "model=e2e-gpt-4o"

echo "==> Recreating container without OURO_WEB_PASSWORD to verify /data persistence"
cat >"$TMP/.env" <<'ENV'
OURO_NAME=ouro-docker-e2e
OURO_WEB_ENABLED=true
OURO_WEB_PORT=41340
OURO_WEB_USER=admin
OURO_SANDBOX=container
ENV

compose up -d --force-recreate ouroboros
CID2=$(compose ps -q ouroboros)
wait_healthy "$CID2"

WEB_PORT="$WEB_PORT" python3 - <<'PY'
import http.cookiejar, os, urllib.error, urllib.parse, urllib.request

base = f"http://127.0.0.1:{os.environ['WEB_PORT']}"
jar = http.cookiejar.CookieJar()

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar), NoRedirect)

def req(method, path, data=None, headers=None):
    hdrs = {"Origin": base}
    if headers:
        hdrs.update(headers)
    r = urllib.request.Request(base + path, data=data, headers=hdrs, method=method)
    try:
        resp = opener.open(r, timeout=10)
        return resp.status, resp.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()

good = urllib.parse.urlencode({"user": "admin", "password": "e2e-strong-password-2026"}).encode()
code, _ = req("POST", "/login", good, {"Content-Type": "application/x-www-form-urlencoded"})
assert code == 303, f"expected login to persist after removing OURO_WEB_PASSWORD, got {code}"

code, llms = req("GET", "/api/llms", None, {"X-Ouro-Web": "1"})
assert code == 200 and "e2e-gpt-4o" in llms, (code, llms)

code, snap = req("POST", "/api/open", b"{}", {"Content-Type": "application/json", "X-Ouro-Web": "1"})
assert code == 200 and "[e2e-gpt-4o] echo: hello from docker e2e" in snap, (code, snap)
PY

echo "docker-e2e: ok"
