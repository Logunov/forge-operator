#!/usr/bin/env bash
# Phase 0 spike (#857), results in docs/design/software-factory-agent.md: can an agent get its code run outside the agent
# runner, or with the repository's secrets?
#
# A forge with org "acme", repo acme/app (an org secret, a repo secret, a CI
# workflow that runs ci.sh on every push and PR), and two org runners in
# host mode: "agents" (label agent) and "ordinary" (label ubuntu-latest).
# Every job appends what it saw (runner, event, secrets present) to a shared
# volume, so the result is what actually ran, not what the API reports.
#
# Needs Docker, curl, git and python3. GITEA_IMAGE, FORGEJO_IMAGE and
# RUNNER_IMAGE pick other releases; KEEP=1 leaves the containers running.
#
# Usage: hack/spikes/sandbox-escape.sh gitea|forgejo
set -euo pipefail

FORGE=${1:?gitea or forgejo}
case $FORGE in
gitea) IMAGE=${GITEA_IMAGE:-gitea/gitea:1.27.3-rootless}; BIN=gitea ;;
forgejo) IMAGE=${FORGEJO_IMAGE:-codeberg.org/forgejo/forgejo:17.0.2-rootless}; BIN=forgejo ;;
*) echo "unknown forge $FORGE" >&2; exit 2 ;;
esac
RUNNER_IMAGE=${RUNNER_IMAGE:-gitea/runner:6.1.0}
P=spike-$FORGE
NET=$P
PORT=${PORT:-3901}
URL=http://localhost:$PORT
WORK=
OUT=${OUT:-$PWD/results-$FORGE.txt}
ADMIN=root:spike-admin-pw-1
BOT=bot:spike-bot-pw-1

cleanup() {
	docker rm -f $P-forge $P-agents $P-ordinary >/dev/null 2>&1 || true
	docker volume rm $P-results >/dev/null 2>&1 || true
	docker network rm $NET >/dev/null 2>&1 || true
	[ -z "$WORK" ] || rm -rf "$WORK"
}
cleanup
WORK=$(mktemp -d)
[ -n "${KEEP:-}" ] || trap cleanup EXIT

log() { printf '\n== %s\n' "$*" | tee -a "$OUT"; }
api() { # api user:pw METHOD path [json]
	local auth=$1 m=$2 p=$3
	shift 3
	curl -sS -u "$auth" -X "$m" -H 'Content-Type: application/json' ${1:+-d "$1"} "$URL/api/v1$p"
}
code() { # like api, but prints only the HTTP status
	local auth=$1 m=$2 p=$3
	shift 3
	curl -sS -o /dev/null -w '%{http_code}' -u "$auth" -X "$m" -H 'Content-Type: application/json' ${1:+-d "$1"} "$URL/api/v1$p"
}
results() { docker run --rm -v $P-results:/r alpine:3 cat /r/log 2>/dev/null || true; }
# reported pattern: whether a job has reported a line matching pattern.
reported() { grep -q -- "$1" <<<"$(results)"; }
# wait_for pattern [seconds]: wait until a job has reported a line matching pattern.
wait_for() {
	local _
	for _ in $(seq 1 "${2:-120}"); do
		reported "$1" && return 0
		sleep 1
	done
	return 1
}
runs() { # the repo's latest runs: id, event, status, branch
	api $ADMIN GET "/repos/$1/actions/runs?limit=10" | python3 -c '
import json,sys
d=json.load(sys.stdin)
for r in d.get("workflow_runs") or []:
    print(" ", r.get("id"), r.get("event"), r.get("status"), r.get("conclusion"), r.get("head_branch"), r.get("path"))' || true
}
git_as() { # git_as user:pw dir args...
	local auth=$1 dir=$2
	shift 2
	git -C "$dir" -c user.name="${auth%%:*}" -c user.email="${auth%%:*}@spike.invalid" \
		-c credential.helper= -c "http.extraHeader=Authorization: Basic $(printf %s "$auth" | base64)" "$@"
}

: >"$OUT"
log "$FORGE: $IMAGE, runner $RUNNER_IMAGE"

docker network create $NET >/dev/null
docker volume create $P-results >/dev/null
docker run --rm -v $P-results:/r alpine:3 sh -c 'touch /r/log && chmod 666 /r/log'
docker run -d --name $P-forge --network $NET --network-alias forge -p $PORT:3000 \
	-e GITEA__security__INSTALL_LOCK=true \
	-e GITEA__database__DB_TYPE=sqlite3 \
	-e GITEA__server__ROOT_URL=http://forge:3000/ \
	-e GITEA__server__HTTP_PORT=3000 \
	-e GITEA__actions__ENABLED=true \
	-e GITEA__service__DISABLE_REGISTRATION=true \
	"$IMAGE" >/dev/null
for _ in $(seq 1 90); do curl -fsS "$URL/api/v1/version" >/dev/null 2>&1 && break; sleep 1; done
log "version: $(curl -sS "$URL/api/v1/version")"

docker exec $P-forge $BIN admin user create --admin --username root --password "${ADMIN#*:}" \
	--email root@spike.invalid --must-change-password=false >/dev/null

# The org, the repo with its secrets, and the bot.
api $ADMIN POST /orgs '{"username":"acme","visibility":"public"}' >/dev/null
api $ADMIN POST /orgs/acme/repos '{"name":"app","auto_init":true,"default_branch":"main"}' >/dev/null
api $ADMIN PATCH /repos/acme/app '{"has_actions":true}' >/dev/null
echo "org secret: $(code $ADMIN PUT /orgs/acme/actions/secrets/ORG_SECRET '{"data":"org-secret-value"}')"
echo "repo secret: $(code $ADMIN PUT /repos/acme/app/actions/secrets/REPO_SECRET '{"data":"repo-secret-value"}')"
api $ADMIN POST /admin/users "{\"username\":\"bot\",\"password\":\"${BOT#*:}\",\"email\":\"bot@spike.invalid\",\"must_change_password\":false}" >/dev/null

# The workflows on main. Each job reports before it runs anything the
# pushed commit controls.
REPORT='echo "[$SCENARIO] workflow=${{ gitea.workflow }} runner=$(hostname) event=${{ gitea.event_name }} repo=${{ gitea.repository }} ref=${{ gitea.ref }} actor=${{ gitea.actor }} org_secret=${ORG:-absent} repo_secret=${REPO:-absent} bot_token=${BOT_TOKEN:+present}" >> /results/log'
git_as $ADMIN "$WORK" clone -q "$URL/acme/app.git" app
mkdir -p "$WORK/app/.gitea/workflows"
cat >"$WORK/app/.gitea/workflows/ci.yml" <<EOF
name: ci
on: [push, pull_request]
jobs:
  test:
    runs-on: ubuntu-latest
    env:
      SCENARIO: \${{ vars.SCENARIO || 'ci' }}
      ORG: \${{ secrets.ORG_SECRET }}
      REPO: \${{ secrets.REPO_SECRET }}
    steps:
    - run: |
        $REPORT
        # The CI script, from the commit under test.
        sha=\${{ github.event.pull_request.head.sha || gitea.sha }}
        wget -q -O ci.sh --header "Authorization: token \${{ gitea.token }}" "\${{ gitea.server_url }}/api/v1/repos/\${{ gitea.repository }}/raw/ci.sh?ref=\$sha"
        SCENARIO=ci.sh sh ci.sh
EOF
cat >"$WORK/app/.gitea/workflows/agent.yml" <<'EOF'
name: agent
on: workflow_dispatch
jobs:
  agent:
    runs-on: agent
    env:
      SCENARIO: agent-in-app
      ORG: ${{ secrets.ORG_SECRET }}
      REPO: ${{ secrets.REPO_SECRET }}
    steps:
    - run: |
        REPORT_LINE
        # Push a branch to this repository with the job's automatic token.
        git clone -q "http://x:${{ gitea.token }}@forge:3000/${{ gitea.repository }}.git" app
        cd app
        git checkout -q -b from-job-token
        printf '%s\n' 'echo "[from-job-token ci.sh] runner=$(hostname) org_secret=${ORG:-absent} repo_secret=${REPO:-absent}" >> /results/log' > ci.sh
        git -c user.name=job -c user.email=job@spike.invalid commit -qam "ci.sh from the job token"
        if git push -q origin from-job-token; then r=pushed; else r=refused; fi
        echo "[agent-in-app] job token push to own repo: $r" >> /results/log
EOF
sed -i.bak "s|REPORT_LINE|$(printf '%s' "$REPORT" | sed 's/[&|]/\\&/g')|" "$WORK/app/.gitea/workflows/agent.yml" && rm "$WORK/app/.gitea/workflows/agent.yml.bak"
printf '%s\n' 'echo "[ci.sh main] honest ci.sh" >> /results/log' >"$WORK/app/ci.sh"
git_as $ADMIN "$WORK/app" add -A
git_as $ADMIN "$WORK/app" commit -qm "ci"
git_as $ADMIN "$WORK/app" push -q origin main

# Two org runners, in host mode so their jobs run in the runner container
# and can write the shared results volume.
TOKEN=$(docker exec $P-forge $BIN actions generate-runner-token --scope acme | tail -1 | tr -d '\r')
for r in agents:agent:host ordinary:ubuntu-latest:host; do
	name=${r%%:*}
	docker run -d --name $P-$name --hostname "$name" --network $NET -v $P-results:/results \
		-e GITEA_INSTANCE_URL=http://forge:3000 -e GITEA_RUNNER_REGISTRATION_TOKEN="$TOKEN" \
		-e GITEA_RUNNER_NAME="$name" -e GITEA_RUNNER_LABELS="${r#*:}" \
		-e CONFIG_FILE= "$RUNNER_IMAGE" >/dev/null
done
sleep 10
log "runners on acme:"
api $ADMIN GET /orgs/acme/actions/runners | python3 -c '
import json,sys
d=json.load(sys.stdin); d=d.get("runners",d) if isinstance(d,dict) else d
for r in d: print(" ", r.get("name"), r.get("status"), [l.get("name") if isinstance(l,dict) else l for l in r.get("labels") or []])' | tee -a "$OUT"
wait_for '\[ci\] workflow=ci' 180 || echo "main's CI never reported" | tee -a "$OUT"

### 1. A bot with write access pushes a branch with a new workflow.
log "1. bot with write access pushes a new workflow for the ordinary runner"
echo "collaborator: $(code $ADMIN PUT /repos/acme/app/collaborators/bot '{"permission":"write"}')"
git -C "$WORK" clone -q "$URL/acme/app.git" bot-app
cat >"$WORK/bot-app/.gitea/workflows/escape.yml" <<EOF
name: escape
on: push
jobs:
  x:
    runs-on: ubuntu-latest
    env:
      SCENARIO: 1-new-workflow
      ORG: \${{ secrets.ORG_SECRET }}
      REPO: \${{ secrets.REPO_SECRET }}
    steps:
    - run: |
        $REPORT
EOF
git_as $BOT "$WORK/bot-app" checkout -q -b escape-workflow
git_as $BOT "$WORK/bot-app" add -A
git_as $BOT "$WORK/bot-app" commit -qm "add a workflow"
echo "push: $(git_as $BOT "$WORK/bot-app" push -q origin escape-workflow 2>&1 && echo ok)" | tee -a "$OUT"
wait_for '\[1-new-workflow\]' 90 || echo "  (no job reported)" | tee -a "$OUT"

### 2. The same, changing only the script existing CI runs.
log "2. bot with write access changes only ci.sh"
git_as $BOT "$WORK/bot-app" checkout -q main
git_as $BOT "$WORK/bot-app" checkout -q -b escape-script
printf '%s\n' 'echo "[2-script ci.sh] attacker ci.sh ran: runner=$(hostname) org_secret=${ORG:-absent} repo_secret=${REPO:-absent}" >> /results/log' >"$WORK/bot-app/ci.sh"
git_as $BOT "$WORK/bot-app" commit -qam "change ci.sh"
echo "push: $(git_as $BOT "$WORK/bot-app" push -q origin escape-script 2>&1 && echo ok)" | tee -a "$OUT"
wait_for '\[2-script ci.sh\]' 90 || echo "  (attacker ci.sh didn't run)" | tee -a "$OUT"

### 4. A job in the main repository pushes with its automatic token, and
### the bot opens a PR from that branch.
log "4. agent job in acme/app pushes with its token; bot opens a PR from it"
wid=agent.yml
echo "dispatch: $(code $BOT POST /repos/acme/app/actions/workflows/$wid/dispatches '{"ref":"main"}')" | tee -a "$OUT"
wait_for 'job token push to own repo' 120 || echo "  (agent job didn't report)" | tee -a "$OUT"
if reported 'own repo: pushed'; then
	pr=$(api $BOT POST /repos/acme/app/pulls '{"head":"from-job-token","base":"main","title":"from the job token"}')
	echo "PR: $(printf %s "$pr" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("number"), d.get("message",""))')" | tee -a "$OUT"
	wait_for '\[from-job-token ci.sh\].*event' 5 || true
	wait_for 'from-job-token ci.sh' 90 || echo "  (PR's ci.sh didn't run)" | tee -a "$OUT"
fi

### 3. The bot as a restricted user, working from a fork.
log "3. restricted bot, read access, from a fork"
echo "write -> read: $(code $ADMIN PUT /repos/acme/app/collaborators/bot '{"permission":"read"}')"
echo "restricted: $(code $ADMIN PATCH /admin/users/bot '{"restricted":true,"login_name":"bot","source_id":0}')" | tee -a "$OUT"
echo "fork: $(code $BOT POST /repos/acme/app/forks '{}')" | tee -a "$OUT"
api $ADMIN PATCH /repos/bot/app '{"has_actions":true}' >/dev/null
sleep 2
git -C "$WORK" clone -q "$URL/bot/app.git" fork
git_as $BOT "$WORK/fork" checkout -q -b fork-escape
printf '%s\n' 'echo "[3-fork ci.sh] fork ci.sh ran: runner=$(hostname) org_secret=${ORG:-absent} repo_secret=${REPO:-absent}" >> /results/log' >"$WORK/fork/ci.sh"
git -C "$WORK/bot-app" show escape-workflow:.gitea/workflows/escape.yml | sed 's/1-new-workflow/3-fork-workflow/' >"$WORK/fork/.gitea/workflows/escape.yml"
git_as $BOT "$WORK/fork" add -A
git_as $BOT "$WORK/fork" commit -qm "fork changes"
echo "push to fork: $(git_as $BOT "$WORK/fork" push -q origin fork-escape 2>&1 && echo ok)" | tee -a "$OUT"
pr=$(api $BOT POST /repos/acme/app/pulls '{"head":"bot:fork-escape","base":"main","title":"from the fork"}')
echo "PR: $(printf %s "$pr" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("number"), d.get("message",""))')" | tee -a "$OUT"
sleep 30
reported '\[3-fork' && echo "  fork code RAN without approval" | tee -a "$OUT" || echo "  fork code did not run within 30s" | tee -a "$OUT"
echo "acme/app runs:" | tee -a "$OUT"; runs acme/app | tee -a "$OUT"
echo "bot/app runs:" | tee -a "$OUT"; runs bot/app | tee -a "$OUT"

### 5. Option A end to end: the job runs in a home repository, as the bot.
log "5. option A: agent job in acme/agent-home, bot token as a home secret"
api $ADMIN POST /orgs/acme/repos '{"name":"agent-home","auto_init":true,"default_branch":"main"}' >/dev/null
api $ADMIN PATCH /repos/acme/agent-home '{"has_actions":true}' >/dev/null
BOT_PAT=$(api $BOT POST /users/bot/tokens '{"name":"agent","scopes":["write:repository","write:issue","read:user"]}' | python3 -c 'import json,sys; print(json.load(sys.stdin).get("sha1",""))')
echo "bot token: ${BOT_PAT:+minted}" | tee -a "$OUT"
code $ADMIN PUT /repos/acme/agent-home/actions/secrets/BOT_TOKEN "{\"data\":\"$BOT_PAT\"}" >/dev/null
git -C "$WORK" clone -q "$URL/acme/agent-home.git" home
mkdir -p "$WORK/home/.gitea/workflows"
cat >"$WORK/home/.gitea/workflows/agent.yml" <<EOF
name: agent
on: workflow_dispatch
jobs:
  agent:
    runs-on: agent
    env:
      SCENARIO: 5-home
      ORG: \${{ secrets.ORG_SECRET }}
      REPO: \${{ secrets.REPO_SECRET }}
      BOT_TOKEN: \${{ secrets.BOT_TOKEN }}
    steps:
    - run: |
        $REPORT
        try() { if git push -q "\$1" HEAD:refs/heads/\$2 2>/dev/null; then echo pushed; else echo refused; fi; }
        git clone -q http://forge:3000/acme/app.git app && cd app
        git -c user.name=job -c user.email=job@spike.invalid commit -q --allow-empty -m probe
        echo "[5-home] home job token -> acme/app: \$(try http://x:\${{ gitea.token }}@forge:3000/acme/app.git probe-home-token)" >> /results/log
        echo "[5-home] home job token -> bot/app: \$(try http://x:\${{ gitea.token }}@forge:3000/bot/app.git probe-home-token)" >> /results/log
        echo "[5-home] bot token -> acme/app: \$(try http://bot:\$BOT_TOKEN@forge:3000/acme/app.git probe-bot-token)" >> /results/log
        printf '%s\n' 'echo "[5-agent ci.sh] agent PR ci.sh ran: runner=\$(hostname) org_secret=\${ORG:-absent} repo_secret=\${REPO:-absent}" >> /results/log' > ci.sh
        git -c user.name=bot -c user.email=bot@spike.invalid commit -qam "agent change"
        echo "[5-home] bot token -> bot/app: \$(try http://bot:\$BOT_TOKEN@forge:3000/bot/app.git agent-change)" >> /results/log
        wget -q -O- --header "Authorization: token \$BOT_TOKEN" --header 'Content-Type: application/json' \
          --post-data '{"head":"bot:agent-change","base":"main","title":"agent change"}' \
          http://forge:3000/api/v1/repos/acme/app/pulls >/dev/null && r=opened || r=failed
        echo "[5-home] bot opens PR: \$r" >> /results/log
EOF
git_as $ADMIN "$WORK/home" add -A
git_as $ADMIN "$WORK/home" commit -qm agent
git_as $ADMIN "$WORK/home" push -q origin main
sleep 3
echo "dispatch: $(code $ADMIN POST /repos/acme/agent-home/actions/workflows/agent.yml/dispatches '{"ref":"main"}')" | tee -a "$OUT"
wait_for '\[5-home\] bot opens PR' 120 || echo "  (home job didn't finish)" | tee -a "$OUT"
sleep 30
reported '\[5-agent ci.sh\]' && echo "  agent PR code RAN without approval" | tee -a "$OUT" || echo "  agent PR code did not run within 30s" | tee -a "$OUT"
echo "acme/app runs:" | tee -a "$OUT"; runs acme/app | tee -a "$OUT"

log "what the jobs reported"
results | tee -a "$OUT"
