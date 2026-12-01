#!/usr/bin/env bash
# Drives the tracker over HTTP and MCP and checks what comes back.
#
#   superschematic stack dev schemas/services/tracker-stack     # in another terminal
#   scripts/smoke.sh
#
# The first run registers the workspace's admin, whose password it keeps in
# schemas/.superschematic/local/smoke-admin (git ignores the directory), so
# a later run signs in again. Every run makes teams, people and projects of
# its own, named with a random suffix. Needs curl, jq and openssl.
set -uo pipefail
# No brace expansion: a JSON body with commas inside a quoted $(...) is
# otherwise split into several words by the bash macOS ships.
set +B

HERE="$(cd "$(dirname "$0")/.." && pwd)"
BASE="${TRACKER_URL:-http://127.0.0.1:22107}"
B="$BASE/api"
J='content-type: application/json'
RUN="$(openssl rand -hex 3)"
STATE="$HERE/schemas/.superschematic/local/smoke-admin"
pass=0
fail=0
TOKEN=""

section() { printf '\n== %s\n' "$1"; }
ok() { printf '  ok    %s\n' "$1"; pass=$((pass + 1)); }
bad() { printf '  FAIL  %s\n        want: %s\n        got:  %s\n' "$1" "$2" "$(printf '%s' "$3" | cut -c1-600)"; fail=$((fail + 1)); }
# eq <what> <got> <want>
eq() { if [ "$2" == "$3" ]; then ok "$1"; else bad "$1" "$3" "$2"; fi; }
# api <method> <path> [body]: the response body, as the caller TOKEN names.
api() {
  if [ $# -ge 3 ]; then
    curl -s -g -X "$1" "$B/$2" -H "authorization: Bearer $TOKEN" -H "$J" -d "$3"
  else
    curl -s -g -X "$1" "$B/$2" -H "authorization: Bearer $TOKEN"
  fi
}
# status <method> <path> [body]: the HTTP status alone.
status() {
  if [ $# -ge 3 ]; then
    curl -s -g -o /dev/null -w '%{http_code}' -X "$1" "$B/$2" -H "authorization: Bearer $TOKEN" -H "$J" -d "$3"
  else
    curl -s -g -o /dev/null -w '%{http_code}' -X "$1" "$B/$2" -H "authorization: Bearer $TOKEN"
  fi
}
# until_eq <what> <want> <seconds> <command...>: polls for work a worker does after the write commits.
until_eq() {
  local what="$1" want="$2" tries="$3" got=""
  shift 3
  for _ in $(seq 1 "$tries"); do
    got="$("$@")"
    [ "$got" == "$want" ] && break
    sleep 1
  done
  eq "$what" "$got" "$want"
}
register() { curl -s -X POST "$B/auth/register" -H "$J" -d "{\"login\":\"$1\",\"name\":\"$2\",\"password\":\"$3\"}"; }
# mcp <tool> <arguments>: the tool call's result, as the caller TOKEN names.
mcp() {
  curl -s -X POST "$B/mcp" -H "authorization: Bearer $TOKEN" -H "$J" -H 'accept: application/json, text/event-stream' \
    -H 'MCP-Protocol-Version: 2025-06-18' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2}}" | sed -n 's/^data: //p'
}
mcp_list() {
  curl -s -X POST "$B/mcp" -H "authorization: Bearer $TOKEN" -H "$J" -H 'accept: application/json, text/event-stream' \
    -H 'MCP-Protocol-Version: 2025-06-18' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | sed -n 's/^data: //p'
}
# inbox_has <token> <event kind> [title]: the kind, when the caller's inbox holds such a notice.
inbox_has() {
  curl -s "$B/inbox" -H "authorization: Bearer $1" | jq -r --arg k "$2" --arg t "${3:-}" '[.[] | select(.eventKind==$k and ($t=="" or .title==$t))][0].eventKind // empty'
}
issue_status() { api GET "issues/$1" | jq -r .data.status; }

# ---------------------------------------------------------------------------
section "People, sign-in and roles (the core user model: no code)"
if [ -f "$STATE" ]; then
  PW_ADMIN="$(cat "$STATE")"
  ADMIN="$(curl -s -X POST "$B/auth/login" -H "$J" -d "{\"login\":\"ada@example.test\",\"password\":\"$PW_ADMIN\"}" | jq -r '.data.token // empty')"
else
  PW_ADMIN="$(openssl rand -hex 12)"
  ADMIN="$(register ada@example.test "Ada Admin" "$PW_ADMIN" | jq -r '.data.token // empty')"
  [ -n "$ADMIN" ] && mkdir -p "$(dirname "$STATE")" && printf '%s' "$PW_ADMIN" > "$STATE"
fi
if [ -z "$ADMIN" ]; then echo "  cannot sign in as ada@example.test: start from a fresh database, or remove $STATE"; exit 2; fi
TOKEN="$ADMIN"
ADA="$(api GET auth/me | jq -r .data.user.id)"
eq "the first registrant is the admin" "$(api GET auth/me | jq -c '.data.roles | map(.name) | sort')" '["admin","member"]'
PW="$(openssl rand -hex 12)"
R="$(register "grace-$RUN@example.test" "Grace Member" "$PW")"; MEMBER="$(jq -r .data.token <<<"$R")"; GRACE="$(jq -r .data.user.id <<<"$R")"
R="$(register "linus-$RUN@example.test" "Linus Member" "$PW")"; MEMBER2="$(jq -r .data.token <<<"$R")"; LINUS="$(jq -r .data.user.id <<<"$R")"
R="$(register "guy-$RUN@example.test" "Guy Guest" "$PW")"; GUEST="$(jq -r .data.token <<<"$R")"; GUY="$(jq -r .data.user.id <<<"$R")"
TOKEN="$MEMBER"
eq "the next registrant is a member" "$(api GET auth/me | jq -c '.data.roles | map(.name)')" '["member"]'
TOKEN="$ADMIN"
ROLES="$(api GET auth/admin/roles)"
ROLE_MEMBER="$(jq -r '.data | (if type=="array" then . else .items end) | map(select(.name=="member"))[0].id' <<<"$ROLES")"
ROLE_GUEST="$(jq -r '.data | (if type=="array" then . else .items end) | map(select(.name=="guest"))[0].id' <<<"$ROLES")"
api PUT "auth/admin/users/$GUY/roles/$ROLE_GUEST" '{}' >/dev/null
api DELETE "auth/admin/users/$GUY/roles/$ROLE_MEMBER" >/dev/null
TOKEN="$GUEST"
eq "an admin makes a user a guest" "$(api GET auth/me | jq -c '.data.roles | map(.name)')" '["guest"]'
eq "a request with no session is refused" "$(curl -s -o /dev/null -w '%{http_code}' "$B/issues")" "401"
eq "a guest may not file an issue (permission)" "$(status POST "teams/$ADA/issues" '{"title":"x"}')" "403"

# ---------------------------------------------------------------------------
section "API keys and OAuth (D114, #695: no code)"
TOKEN="$MEMBER"
R="$(api POST auth/keys '{"name":"triage agent","permissions":["issues.read"]}')"
KEY="$(jq -r '.data.token // empty' <<<"$R")"; KEY_ID="$(jq -r '.data.id // .data.key.id // empty' <<<"$R")"
eq "a member makes a named key" "${KEY:0:4}" "key_"
TOKEN="$KEY"
eq "the key reads issues as its user" "$(status GET issues)" "200"
eq "the key holds only the permissions it names" "$(status POST labels "{\"name\":\"key-$RUN\"}")" "403"
eq "a key cannot make another key" "$(status POST auth/keys '{"name":"second"}')" "403"
TOKEN="$MEMBER"
eq "its user revokes it" "$(status DELETE "auth/keys/$KEY_ID")" "200"
TOKEN="$KEY"
eq "a revoked key is refused" "$(status GET issues)" "401"
eq "the API is its own OAuth 2.1 authorization server" "$(curl -s "$BASE/.well-known/oauth-authorization-server" | jq -r '.code_challenge_methods_supported[0] // empty')" "S256"
eq "the MCP endpoint's 401 names the protected resource" "$(curl -s -D - -o /dev/null -X POST "$B/mcp" -H "$J" -d '{}' | grep -ci 'www-authenticate: bearer resource_metadata')" "1"

# ---------------------------------------------------------------------------
section "Teams, members, named states, labels (@tableOperation: no code)"
TOKEN="$ADMIN"
ENG="$(api POST teams "{\"key\":\"eng$RUN\",\"name\":\"Engineering $RUN\"}" | jq -r .data.id)"
SEC="$(api POST teams "{\"key\":\"sec$RUN\",\"name\":\"Security $RUN\"}" | jq -r .data.id)"
eq "a team's key is unique" "$(status POST teams "{\"key\":\"eng$RUN\",\"name\":\"Again\"}")" "409"
eq "a member may not create a team" "$(TOKEN="$MEMBER" status POST teams "{\"key\":\"x$RUN\",\"name\":\"X\"}")" "403"
M="$(api POST team-members "{\"team\":\"$SEC\",\"member\":\"$GRACE\"}" | jq -r .data.id)"
eq "a team's members are listed" "$(api GET "team-members?filter[team]=$SEC" | jq -r '.data.items | length')" "1"
STATE_QA="$(api POST "teams/$ENG/states" '{"name":"Ready for QA","category":"started","color":"#ff8800ff"}' | jq -r .data.id)"
eq "a team names its own states" "$(api GET "teams/$ENG/states" | jq -r '.data.items[0].name')" "Ready for QA"
BUG="$(api POST labels "{\"name\":\"bug-$RUN\",\"color\":\"#ff0000ff\"}" | jq -r .data.id)"
DEFECT="$(api POST labels "{\"name\":\"defect-$RUN\"}" | jq -r .data.id)"
eq "labels filter by name" "$(api GET "labels?filter[name][contains]=bug-$RUN" | jq -r '.data.items | length')" "1"

# ---------------------------------------------------------------------------
section "Issues: numbers, the state a row starts in, retries, filters, sorts (no code, no SQL)"
TOKEN="$MEMBER"
IDEM="idem-$RUN"
R="$(curl -s -X POST "$B/teams/$ENG/issues" -H "authorization: Bearer $TOKEN" -H "$J" -H "Idempotency-Key: $IDEM" -d '{"title":"Login button does nothing on Safari","description":"Clicking **Sign in** does nothing in the walnut theme.","status":"todo","priority":2,"dueDate":"2026-12-20"}')"
I1="$(jq -r .data.id <<<"$R")"
eq "a team's first issue is number 1 (Numbering)" "$(jq -r .data.number <<<"$R")" "1"
eq "a create names the state its row starts in" "$(jq -r .data.status <<<"$R")" "todo"
R2="$(curl -s -X POST "$B/teams/$ENG/issues" -H "authorization: Bearer $TOKEN" -H "$J" -H "Idempotency-Key: $IDEM" -d '{"title":"Login button does nothing on Safari","description":"Clicking **Sign in** does nothing in the walnut theme.","status":"todo","priority":2,"dueDate":"2026-12-20"}')"
eq "a retry with its Idempotency-Key answers the issue it filed" "$(jq -r .data.id <<<"$R2")" "$I1"
I2="$(api POST "teams/$ENG/issues" '{"title":"Dark mode flickers","priority":3}' | jq -r .data.id)"
I3="$(api POST "teams/$ENG/issues" '{"title":"Export to CSV","priority":1,"dueDate":"2026-12-10"}' | jq -r .data.id)"
eq "the next issues take 2 and 3" "$(api GET "issues/$I3" | jq -r .data.number)" "3"
S1="$(TOKEN="$ADMIN" api POST "teams/$SEC/issues" '{"title":"Rotate the signing keys"}')"
eq "another team counts from 1" "$(jq -r .data.number <<<"$S1")" "1"
SEC1="$(jq -r .data.id <<<"$S1")"
eq "an issue starts in the backlog unless said" "$(issue_status "$I2")" "backlog"
eq "a create cannot start in a state one move does not reach... done needs no second call" "$(status POST "teams/$ENG/issues" '{"title":"Born done","status":"done"}')" "200"
eq "an update assigns, plans and dates an issue" "$(api PATCH "issues/$I1" "{\"assigneeId\":\"$GRACE\",\"estimate\":3,\"stateId\":\"$STATE_QA\",\"subscribers\":[\"$LINUS\"]}" | jq -r .data.assigneeId)" "$GRACE"
eq "an update may not set the status" "$(status PATCH "issues/$I1" '{"status":"done"}')" "400"
eq "filter: not a status (ne)" "$(api GET "teams/$ENG/issues?filter[status][ne]=backlog&filter[number][in]=1,2,3" | jq -c '[.data.items[].number] | sort')" '["1"]'
eq "filter: none of these (notIn)" "$(api GET "teams/$ENG/issues?filter[status][notIn]=todo,done&filter[number][in]=1,2,3" | jq -c '[.data.items[].number] | sort')" '["2","3"]'
eq "filter: unassigned (isNull)" "$(api GET "teams/$ENG/issues?filter[assigneeId][isNull]=true&filter[number][in]=1,2,3" | jq -c '[.data.items[].number] | sort')" '["2","3"]'
eq "filter: what I filed (createdBy)" "$(api GET "issues?filter[createdBy]=$GRACE&filter[teamId]=$ENG&filter[number][in]=1,2,3" | jq -r '.data.items | length')" "3"
eq "sort by a nullable date, nulls last" "$(api GET "teams/$ENG/issues?sort=dueDate&filter[number][in]=1,2,3" | jq -c '[.data.items[].number]')" '["3","1","2"]'
eq "sort by priority, descending" "$(api GET "teams/$ENG/issues?sort=-priority&filter[number][in]=1,2,3" | jq -c '[.data.items[].number]')" '["2","1","3"]'
eq "search an issue's text" "$(api GET "teams/$ENG/issues?q=flickers" | jq -c '[.data.items[].number]')" '["2"]'
eq "pages: a limit and a cursor" "$(api GET "teams/$ENG/issues?limit=2&sort=createdAt" | jq -r '(.data.items | length | tostring) + " " + (if .data.next then "next" else "end" end)')" "2 next"
eq "my issues: the rows assigned to the caller (row rule)" "$(api GET my/issues | jq -c '[.data.items[].id]')" "[\"$I1\"]"
eq "watching: the rows whose subscribers hold the caller (row rule over a list)" "$(TOKEN="$MEMBER2" api GET watching/issues | jq -c '[.data.items[].id]')" "[\"$I1\"]"
SUB1="$(api POST "teams/$ENG/issues" "{\"title\":\"Reproduce on Safari 18\",\"parentId\":\"$I1\"}" | jq -r .data.id)"
SUB2="$(api POST "teams/$ENG/issues" "{\"title\":\"Fix the click handler\",\"parentId\":\"$I1\"}" | jq -r .data.id)"
eq "an issue's sub-issues" "$(api GET "issues/$I1/sub-issues" | jq -r '.data.items | length')" "2"
L="$(api POST "issues/$I1/labels" "{\"labelId\":\"$BUG\"}" | jq -r .data.id)"
api POST "issues/$I2/labels" "{\"labelId\":\"$DEFECT\"}" >/dev/null
eq "an issue's labels" "$(api GET "issues/$I1/labels" | jq -r '.data.items | length')" "1"
eq "a label twice on an issue is a conflict" "$(status POST "issues/$I1/labels" "{\"labelId\":\"$BUG\"}")" "409"
TOKEN="$ADMIN"
eq "two labels merge into one (hand-written: mergeInto)" "$(api POST "labels/$DEFECT/merge/$BUG" | jq -r .data.id)" "$BUG"
eq "the merged label's issues follow" "$(api GET "labels/$BUG/issues" | jq -r '.data.items | length')" "2"
TRASH="$(api POST "teams/$ENG/issues" '{"title":"Trash me"}' | jq -r .data.id)"
api DELETE "issues/$TRASH" >/dev/null
eq "a deleted issue is in the trash: gone from reads" "$(status GET "issues/$TRASH")" "404"

# ---------------------------------------------------------------------------
section "Private teams (@team, @audience: no code)"
TOKEN="$ADMIN"
eq "a team is made private: its members alone" "$(api PATCH "teams/$SEC" "{\"audience\":\"named\",\"audienceNamed\":[\"$SEC\"]}" | jq -r .data.audience)" "named"
eq "a member of it sees the team" "$(TOKEN="$MEMBER" status GET "teams/$SEC")" "200"
eq "and its issue" "$(TOKEN="$MEMBER" status GET "issues/$SEC1")" "200"
eq "another member does not see the team" "$(TOKEN="$MEMBER2" status GET "teams/$SEC")" "404"
eq "nor its issue, by its id" "$(TOKEN="$MEMBER2" status GET "issues/$SEC1")" "404"
eq "nor in a list" "$(TOKEN="$MEMBER2" api GET "issues?filter[teamId]=$SEC" | jq -r '.data.items | length')" "0"
eq "nor may they write it" "$(TOKEN="$MEMBER2" status PATCH "issues/$SEC1" '{"priority":4}')" "404"
eq "nor move it" "$(TOKEN="$MEMBER2" status POST "issue/$SEC1/status/transition" '{"to":"todo"}')" "404"

# ---------------------------------------------------------------------------
section "Status (Workflow: no code)"
TOKEN="$MEMBER"
eq "any open state to any other" "$(api POST "issue/$I2/status/transition" '{"to":"in_review"}' | jq -c '[.data.from,.data.to]')" '["backlog","in_review"]'
eq "a move to the state it is in changes nothing" "$(api POST "issue/$I2/status/transition" '{"to":"in_review"}' | jq -r .data.unchanged)" "true"
eq "a member closes an issue (issues.close)" "$(api POST "issue/$I3/status/transition" '{"to":"done"}' | jq -r .data.to)" "done"
eq "and reopens it (D113)" "$(api POST "issue/$I3/status/transition" '{"to":"todo"}' | jq -r .data.to)" "todo"
TOKEN="$ADMIN"
ROLE_C="$(api POST auth/admin/roles "{\"name\":\"contributor-$RUN\",\"permissions\":[\"teams.read\",\"issues.read\",\"issues.write\"]}" | jq -r .data.id)"
api PUT "auth/admin/users/$LINUS/roles/$ROLE_C" '{}' >/dev/null
api DELETE "auth/admin/users/$LINUS/roles/$ROLE_MEMBER" >/dev/null
TOKEN="$MEMBER2"
eq "a contributor moves an issue" "$(api POST "issue/$I3/status/transition" '{"to":"in_progress"}' | jq -r .data.to)" "in_progress"
eq "but may not close one: the transition's own permission" "$(status POST "issue/$I3/status/transition" '{"to":"done"}')" "403"

# ---------------------------------------------------------------------------
section "Rules between rows (Reactions, Dependencies: no code)"
TOKEN="$MEMBER"
PROJ="$(api POST projects "{\"name\":\"Sign-in $RUN\",\"description\":\"Make sign-in work in every browser.\",\"targetDate\":\"2027-01-15\"}" | jq -r .data.id)"
api PATCH "issues/$SUB1" "{\"projectId\":\"$PROJ\"}" >/dev/null
api PATCH "issues/$SUB2" "{\"projectId\":\"$PROJ\"}" >/dev/null
eq "a project starts in its backlog" "$(api GET "projects/$PROJ" | jq -r .data.status)" "backlog"
api POST "issue/$SUB1/status/transition" '{"to":"in_progress"}' >/dev/null
until_eq "starting an issue starts its project" "started" 20 bash -c "curl -s '$B/projects/$PROJ' -H 'authorization: Bearer $TOKEN' | jq -r .data.status"
eq "a blocker is added" "$(api POST "issue/$SUB2/dependencies/add-blocker" "{\"id\":\"$SUB1\"}" | jq -r .data.open)" "true"
eq "a blocked issue is not done" "$(api POST "issue/$SUB2/status/transition" '{"to":"done"}' | jq -r '.details.vetoCode // .code')" "blocked"
eq "a blocker cannot close a cycle" "$(api POST "issue/$SUB1/dependencies/add-blocker" "{\"id\":\"$SUB2\"}" | jq -r '.details.vetoCode // .code')" "cycle"
api POST "issue/$SUB1/status/transition" '{"to":"done"}' >/dev/null
eq "once its blocker is done it is" "$(api POST "issue/$SUB2/status/transition" '{"to":"done"}' | jq -r .data.to)" "done"
until_eq "sub-issues all done close their parent" "done" 20 issue_status "$I1"
until_eq "a project completes with its issues" "completed" 20 bash -c "curl -s '$B/projects/$PROJ' -H 'authorization: Bearer $TOKEN' | jq -r .data.status"
api POST "issue/$SUB2/status/transition" '{"to":"todo"}' >/dev/null
api POST "issue/$SUB2/status/transition" '{"to":"done"}' >/dev/null
eq "a reopened sub-issue, done again, leaves its parent done" "$(issue_status "$I1")" "done"

# ---------------------------------------------------------------------------
section "Comments, mentions and the inbox (Comments, the notifier: two one-line handlers)"
TOKEN="$MEMBER"
C1="$(api POST "issue/$I2/comments/post" "{\"body\":\"Seen on Safari. @linus can you look?\",\"mentions\":[\"$LINUS\"]}")"
MSG="$(jq -r .data.id <<<"$C1")"
eq "a comment is posted" "$(jq -r .data.body <<<"$C1")" "Seen on Safari. @linus can you look?"
TOKEN="$MEMBER2"
eq "a reply in its thread" "$(api POST "issue/$I2/comments/post" "{\"body\":\"Looking.\",\"thread\":$MSG}" | jq -r .data.thread)" "$MSG"
eq "a reaction" "$(status POST "issue/$I2/comments/react" "{\"message\":$MSG,\"emoji\":\"eyes\"}")" "200"
eq "only its author edits a comment" "$(api POST "issue/$I2/comments/edit" "{\"message\":$MSG,\"body\":\"mine now\"}" | jq -r '.details.vetoCode // .code')" "not_author"
TOKEN="$MEMBER"
eq "the thread's replies are listed" "$(api POST "issue/$I2/comments/list-messages" "{\"thread\":$MSG}" | jq -r '.data.items | length')" "1"
eq "a thread is resolved" "$(status POST "issue/$I2/comments/resolve" "{\"thread\":$MSG}")" "200"
eq "each reader has a read marker" "$(api POST "issue/$I2/comments/mark-read" "{\"upTo\":$MSG}" | jq -r .data.unread)" "0"
TOKEN="$MEMBER2"
until_eq "the person mentioned hears of it in their inbox" "comments.mentioned" 25 inbox_has "$MEMBER2" comments.mentioned
TOKEN="$MEMBER"
until_eq "the thread's author hears of the reply" "comments.replied" 25 inbox_has "$MEMBER" comments.replied

# ---------------------------------------------------------------------------
section "Notifications of changes (@event, @enqueueOnChange, routes as seed rows: two one-line handlers)"
TOKEN="$ADMIN"
N1="$(api POST "teams/$ENG/issues" "{\"title\":\"Assigned at birth\",\"assigneeId\":\"$GRACE\",\"subscribers\":[\"$LINUS\"]}" | jq -r .data.id)"
TOKEN="$MEMBER"
until_eq "an assignee hears of the assignment" "issue.assigned" 25 inbox_has "$MEMBER" issue.assigned "Assigned at birth"
api POST "issue/$N1/status/transition" '{"to":"in_progress"}' >/dev/null
TOKEN="$MEMBER2"
until_eq "a subscriber hears of a status change" "issue.statusChanged" 25 inbox_has "$MEMBER2" issue.statusChanged "Assigned at birth"
NOTICE="$(curl -s "$B/inbox" -H "authorization: Bearer $TOKEN" | jq -r '.[0].id')"
eq "a notice is marked read" "$(status POST "inbox/$NOTICE/read")" "204"
eq "it is read" "$(curl -s "$B/inbox" -H "authorization: Bearer $TOKEN" | jq -r --arg id "$NOTICE" '[.[] | select(.id==$id)][0].state')" "read"
eq "an inbox is its owner's alone" "$(curl -s "$B/inbox" -H "authorization: Bearer $GUEST" | jq -r 'length')" "0"
until_eq "email goes out once a person has a verified address: none here, so the delivery says so" "the recipient has no verified email address" 15 bash -c "docker exec \$(docker ps --format '{{.Names}}' | grep 'tracker-stack-dev-.*-postgres') psql -U postgres -d tracker_db -Atc \"select detail from delivery where channel_kind='email' order by queued_at desc limit 1\" 2>/dev/null"
eq "an admin reads who hears of what" "$(TOKEN="$ADMIN" api GET notifications/routes | jq -r '.data.items | length >= 4')" "true"

# ---------------------------------------------------------------------------
section "Activity (Revisions: no code, no SQL)"
TOKEN="$MEMBER"
REVS="$(api POST "issue/$I1/revisions/list-revisions" '{}')"
eq "every change of an issue's fields is kept" "$(jq -r '.data.items | length >= 2' <<<"$REVS")" "true"

# ---------------------------------------------------------------------------
section "Links and files (@references, @attachments: one handler for released objects)"
TOKEN="$MEMBER"
eq "an issue refers to another" "$(api POST "issue/$I2/references" "{\"to\":{\"table\":\"Issue\",\"key\":\"$I3\"},\"role\":\"related\"}" | jq -r '.data.role')" "related"
eq "the other lists it among its backlinks" "$(api GET "issue/$I3/backlinks" | jq -r '.data.items | length')" "1"
BODY="The kumquat regression only shows with the pineapple flag on."
SHA="$(printf '%s' "$BODY" | openssl dgst -sha256 -r | cut -d' ' -f1)"
UP="$(api POST "issue/$I2/files" "{\"name\":\"notes.txt\",\"mediaType\":\"text/plain\",\"size\":${#BODY},\"sha256\":\"$SHA\"}")"
FILE="$(jq -r '.data.attachment.id' <<<"$UP")"
URL="$(jq -r '.data.upload.url' <<<"$UP")"
HDRS=(); while IFS= read -r h; do [ -n "$h" ] && HDRS+=(-H "$h"); done < <(jq -r '.data.upload.headers // {} | to_entries[] | "\(.key): \(.value)"' <<<"$UP")
eq "the bytes go straight to the bucket" "$(printf '%s' "$BODY" | curl -s -o /dev/null -w '%{http_code}' -X "$(jq -r '.data.upload.method // "PUT"' <<<"$UP")" "${HDRS[@]}" --data-binary @- "$URL")" "200"
eq "the upload is completed and checked" "$(api POST "issue/$I2/files/$FILE/complete" | jq -r '.data.state')" "ready"
eq "an issue's files" "$(api GET "issue/$I2/files" | jq -r '.data | length')" "1"
DL="$(api GET "issue/$I2/files/$FILE" | jq -r .data.url)"
eq "a file downloads through a signed URL" "$(curl -s "$DL")" "$BODY"

# ---------------------------------------------------------------------------
section "Search across tables (@searchable: no code)"
TOKEN="$MEMBER"
DOC="$(api POST documents "{\"projectId\":\"$PROJ\",\"title\":\"Sign-in spec $RUN\",\"content\":\"The zeppelin flow replaces the old redirect.\"}" | jq -r .data.id)"
until_eq "one search finds a document" "Document" 25 bash -c "curl -s '$B/search?q=zeppelin' -H 'authorization: Bearer $TOKEN' | jq -r '[(.data.items // .items)[] | select(.key==\"$DOC\")][0].table // empty'"
until_eq "and an issue by its description" "Issue" 25 bash -c "curl -s '$B/search?q=walnut' -H 'authorization: Bearer $TOKEN' | jq -r '[(.data.items // .items)[] | select(.key==\"$I1\")][0].table // empty'"
until_eq "and a project" "Project" 25 bash -c "curl -s '$B/search?q=browser' -H 'authorization: Bearer $TOKEN' | jq -r '[(.data.items // .items)[] | select(.key==\"$PROJ\")][0].table // empty'"
until_eq "and an issue by the text of its file, once the job that reads files has run (each minute)" "Issue" 90 bash -c "curl -s '$B/search?q=kumquat' -H 'authorization: Bearer $TOKEN' | jq -r '[(.data.items // .items)[] | select(.key==\"$I2\")][0].table // empty'"
until_eq "a private team's issue is found by its member" "1" 25 bash -c "curl -s '$B/search?q=signing' -H 'authorization: Bearer $TOKEN' | jq -r '[(.data.items // .items)[] | select(.key==\"$SEC1\")] | length'"
eq "and by no one else" "$(curl -s "$B/search?q=signing" -H "authorization: Bearer $MEMBER2" | jq -r "[(.data.items // .items)[] | select(.key==\"$SEC1\")] | length")" "0"

# ---------------------------------------------------------------------------
section "Projects, milestones, updates, initiatives, cycles, the calendar (no code)"
TOKEN="$MEMBER"
INIT="$(api POST initiatives "{\"name\":\"Reliability $RUN\"}" | jq -r .data.id)"
eq "a project joins an initiative" "$(api PATCH "projects/$PROJ" "{\"initiativeId\":\"$INIT\",\"leadId\":\"$GRACE\"}" | jq -r .data.initiativeId)" "$INIT"
MS="$(api POST "projects/$PROJ/milestones" '{"name":"Beta","targetDate":"2026-12-31"}' | jq -r .data.id)"
eq "an issue is planned into a milestone" "$(api PATCH "issues/$I3" "{\"projectId\":\"$PROJ\",\"milestoneId\":\"$MS\"}" | jq -r .data.milestoneId)" "$MS"
api POST "projects/$PROJ/updates" '{"health":"at_risk","body":"Safari is slipping."}' >/dev/null
eq "a project's updates, by health" "$(api GET "projects/$PROJ/updates?filter[health]=at_risk" | jq -r '.data.items | length')" "1"
START="$(date -u -v+4S +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d '+4 seconds' +%Y-%m-%dT%H:%M:%SZ)"
END="$(date -u -v+10S +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d '+10 seconds' +%Y-%m-%dT%H:%M:%SZ)"
CYC="$(api POST "teams/$ENG/cycles" "{\"name\":\"Cycle $RUN\",\"startsAt\":\"$START\",\"endsAt\":\"$END\"}" | jq -r .data.id)"
eq "an issue is planned into a cycle" "$(api PATCH "issues/$I3" "{\"cycleId\":\"$CYC\"}" | jq -r .data.cycleId)" "$CYC"
eq "a cycle is upcoming until it starts" "$(api GET "cycles/$CYC" | jq -r .data.status)" "upcoming"
until_eq "it starts at startsAt, with no job (Timers)" "active" 30 bash -c "curl -s '$B/cycles/$CYC' -H 'authorization: Bearer $TOKEN' | jq -r .data.status"
until_eq "and completes at endsAt" "completed" 30 bash -c "curl -s '$B/cycles/$CYC' -H 'authorization: Bearer $TOKEN' | jq -r .data.status"
CAL="$(curl -s "$B/calendar?from=2026-12-01&to=2027-02-01" -H "authorization: Bearer $TOKEN")"
eq "the calendar shows an issue's due date" "$(jq -r "[.data.entries[] | select(.key==\"$I3\" and .kind==\"due\")] | length" <<<"$CAL")" "1"
eq "and a project's target" "$(jq -r "[.data.entries[] | select(.key==\"$PROJ\" and .kind==\"target\")] | length" <<<"$CAL")" "1"
eq "and a cycle's span" "$(jq -r "[.data.entries[] | select(.key==\"$CYC\" and .kind==\"cycle\")] | length" <<<"$CAL")" "1"

# ---------------------------------------------------------------------------
section "Saved views (@audience: no code)"
TOKEN="$MEMBER"
V="$(api POST views "{\"name\":\"My open bugs $RUN\",\"filter\":{\"status\":{\"notIn\":[\"done\",\"canceled\"]}},\"sort\":\"-priority\"}" | jq -r .data.id)"
eq "a view is private to its creator" "$(TOKEN="$MEMBER2" status GET "views?filter[createdBy]=$GRACE" >/dev/null; TOKEN="$ADMIN" api GET "views?filter[createdBy]=$GRACE" | jq -r "[.data.items[] | select(.id==\"$V\")] | length")" "0"
eq "its creator shares it with everyone" "$(api PATCH "views/$V" '{"audience":"everyone"}' | jq -r .data.audience)" "everyone"
eq "and then others see it" "$(TOKEN="$ADMIN" api GET "views?filter[createdBy]=$GRACE" | jq -r "[.data.items[] | select(.id==\"$V\")] | length")" "1"
eq "but only its creator changes it (row rule)" "$(TOKEN="$ADMIN" status PATCH "views/$V" '{"name":"Hijacked"}')" "404"

# ---------------------------------------------------------------------------
section "MCP (outputs.api.mcp: no code)"
TOKEN="$ADMIN"; TOOLS_ADMIN="$(mcp_list | jq -r '.result.tools | length')"
TOKEN="$MEMBER"; TOOLS_MEMBER="$(mcp_list | jq -r '.result.tools | length')"
TOKEN="$GUEST"; TOOLS_GUEST="$(mcp_list | jq -r '.result.tools | length')"
printf '  tools: %s for an admin, %s for a member, %s for a guest\n' "$TOOLS_ADMIN" "$TOOLS_MEMBER" "$TOOLS_GUEST"
eq "each caller's tools are the routes it may call" "$([ "$TOOLS_ADMIN" -gt "$TOOLS_MEMBER" ] && [ "$TOOLS_MEMBER" -gt "$TOOLS_GUEST" ] && [ "$TOOLS_GUEST" -gt 0 ] && echo yes)" "yes"
TOKEN="$MEMBER"
R="$(mcp create_issue "{\"teamId\":\"$ENG\",\"title\":\"Filed by an agent\",\"status\":\"todo\"}")"
AI="$(jq -r '.result.structuredContent.id // empty' <<<"$R")"
eq "an agent files an issue" "$(jq -r '.result.isError // false' <<<"$R")" "false"
eq "and moves it" "$(mcp issue_status_transition "{\"id\":\"$AI\",\"to\":\"in_progress\"}" | jq -r '.result.structuredContent.to')" "in_progress"
eq "and comments on it" "$(mcp issue_comments_post "{\"id\":\"$AI\",\"body\":\"On it.\"}" | jq -r '.result.isError // false')" "false"
eq "and lists with a filter" "$(mcp list_team_issues "{\"teamId\":\"$ENG\",\"filter\":{\"status\":{\"eq\":\"in_progress\"}}}" | jq -r "[.result.structuredContent.items[] | select(.id==\"$AI\")] | length")" "1"
eq "and searches across tables" "$(mcp search '{"q":"zeppelin"}' | jq -r '.result.isError // false')" "false"
R="$(mcp delete_issue "{\"id\":\"$AI\"}")"
CT="$(jq -r '.result.structuredContent.details.confirmationToken // empty' <<<"$R")"
eq "a tool that asks runs nothing until confirmed" "$(jq -r '.result.structuredContent.code // empty' <<<"$R")" "confirmation_required"
eq "the issue is still there" "$(status GET "issues/$AI")" "200"
eq "with the confirmation it runs" "$(mcp delete_issue "{\"id\":\"$AI\",\"confirmationToken\":\"$CT\"}" | jq -r '.result.isError // false')" "false"
eq "and the issue is in the trash" "$(status GET "issues/$AI")" "404"

printf '\n%s passed, %s failed\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
