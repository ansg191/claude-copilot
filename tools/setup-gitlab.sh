#!/usr/bin/env bash
# Sets up the local GitLab from compose.yaml for the bot, and writes what the
# bot needs into .env. Safe to run again: it reuses what already exists.
#
#   bazel run //tools:setup-gitlab
#
# It starts GitLab (if needed) and waits for it, prints the root password,
# then, through the API with a temporary admin token:
#   1. creates the bot's service account,
#   2. creates the bot's git token (GITLAB_TOKEN) and MCP token
#      (GITLAB_MCP_TOKEN), revoking older ones of the same name,
#   3. creates the project root/<project> and adds the bot as a Developer,
#   4. allows webhooks to the local network and adds the project webhook.
#
# Settings, from the environment:
#   BOT_USERNAME  the bot's username (default claude)
#   PROJECT_NAME  the project to create under root (default test)
#   WEBHOOK_URL   where GitLab sends webhooks (default http://host.docker.internal:8080/)
#
# GitLab's address is host.docker.internal, so the host must resolve that name
# (see compose.yaml): add "127.0.0.1 host.docker.internal" to /etc/hosts.
#
# Needs bash 4.4 or newer, docker, curl and jq.
set -euo pipefail
# Fail inside $(...) too, so a failed API call stops the script there.
shopt -s inherit_errexit

# `bazel run` starts the script in its runfiles; work in the source tree.
cd "${BUILD_WORKSPACE_DIRECTORY:-$(dirname "$0")/..}"

GITLAB_URL=http://host.docker.internal:8929
API=$GITLAB_URL/api/v4
BOT_USERNAME=${BOT_USERNAME:-claude}
PROJECT_NAME=${PROJECT_NAME:-test}
WEBHOOK_URL=${WEBHOOK_URL:-http://host.docker.internal:8080/}

GIT_TOKEN_NAME=claude-copilot-git
MCP_TOKEN_NAME=claude-copilot-mcp

# MCP_TOKEN_SCOPES are the fine-grained permissions of the MCP token.
# execute_mcp_tool lets it call the MCP server at all; the rest are what the
# tools check. They apply to every project the bot is a member of.
MCP_TOKEN_SCOPES='[
  {"access": "user", "permissions": ["execute_mcp_tool"]},
  {"access": "all_memberships", "permissions": [
    "read_project", "read_repository", "read_code", "read_commit", "read_branch", "read_label",
    "read_work_item", "create_work_item", "update_work_item",
    "read_merge_request", "create_merge_request", "update_merge_request",
    "read_pipeline", "read_job"]}
]'

ADMIN_TOKEN=""

# call_api METHOD PATH [CURL ARGS...] calls the GitLab API as root and prints
# the response body. On an HTTP error it prints the body to stderr and fails.
call_api() {
  local method=$1 path=$2
  shift 2
  local body
  if ! body=$(curl -sS --fail-with-body -X "$method" -H "PRIVATE-TOKEN: $ADMIN_TOKEN" "$API$path" "$@"); then
    echo "error: $method $path: $body" >&2
    return 1
  fi
  printf '%s\n' "$body"
}

# wait_for DESCRIPTION COMMAND... runs COMMAND every 5 seconds until it
# succeeds, giving up after 15 minutes.
wait_for() {
  local description=$1
  shift
  local deadline=$((SECONDS + 900))
  until "$@"; do
    if ((SECONDS > deadline)); then
      echo "error: timed out waiting for $description" >&2
      exit 1
    fi
    sleep 5
  done
}

# check_gitlab_host fails with a hint if the host cannot resolve GitLab's
# hostname. Otherwise is_api_up would just time out.
check_gitlab_host() {
  local code=0
  curl -s -o /dev/null --max-time 5 "$GITLAB_URL" || code=$?
  # curl exits with 6 when it cannot resolve the host.
  if ((code == 6)); then
    echo "error: cannot resolve host.docker.internal; add this line to /etc/hosts:" >&2
    echo "  127.0.0.1 host.docker.internal" >&2
    exit 1
  fi
}

is_reconfigure_done() {
  # [r] keeps pgrep from matching its own command line.
  ! docker compose exec -T gitlab pgrep -f 'gitlab-ctl [r]econfigure' >/dev/null
}

is_api_up() {
  # Without a token, a working API answers 401.
  [[ $(curl -s -o /dev/null -w '%{http_code}' "$API/version") == 401 ]]
}

# start_gitlab starts the GitLab container and waits until it serves the API.
# On first boot the container reports healthy while `gitlab-ctl reconfigure`
# is still setting GitLab up and restarting its services, which drops
# requests, so it also waits for that to finish.
start_gitlab() {
  echo "Starting GitLab and waiting until it is ready (a few minutes on first boot)..."
  docker compose up -d --wait --wait-timeout 900 gitlab
  wait_for "gitlab-ctl reconfigure to finish" is_reconfigure_done
  wait_for "the GitLab API" is_api_up
}

# print_root_password prints root's first password, which GitLab deletes
# after 24 hours.
print_root_password() {
  local password
  password=$(docker compose exec -T gitlab cat /etc/gitlab/initial_root_password 2>/dev/null |
    sed -n 's/^Password: //p' || true)
  if [[ -n $password ]]; then
    echo "Root password: $password"
  else
    echo "Root password: GitLab has deleted the initial password file (it does so after 24 hours)."
  fi
}

# create_admin_token creates a root token for this script with the Rails
# runner, since there is no token to call the API with yet. It expires in a
# day, and revoke_admin_token revokes it when the script exits.
create_admin_token() {
  echo "Creating a temporary admin token..."
  ADMIN_TOKEN=$(docker compose exec -T gitlab gitlab-rails runner '
    user = User.find_by_username("root")
    result = PersonalAccessTokens::CreateService.new(
      current_user: user, target_user: user, organization_id: user.organization_id,
      params: { name: "setup-gitlab", scopes: [:api], expires_at: 1.day.from_now },
    ).execute
    abort("error: #{result.message}") unless result.success?
    puts "TOKEN=#{result.payload[:personal_access_token].token}"
  ' 2> >(grep -v 'DEPRECATION WARNING' >&2) | sed -n 's/^TOKEN=//p')
  if [[ -z $ADMIN_TOKEN ]]; then
    echo "error: could not create the admin token" >&2
    exit 1
  fi
  trap revoke_admin_token EXIT
}

revoke_admin_token() {
  call_api DELETE /personal_access_tokens/self >/dev/null || true
}

# find_or_create_bot prints the bot's user ID, creating its service account
# first if it does not exist.
find_or_create_bot() {
  local id
  id=$(call_api GET "/users?username=$BOT_USERNAME" | jq -r '.[0].id // empty')
  if [[ -z $id ]]; then
    echo "Creating service account @$BOT_USERNAME..." >&2
    id=$(call_api POST /service_accounts --data-urlencode "username=$BOT_USERNAME" --data-urlencode "name=Claude" | jq -r .id)
  fi
  echo "$id"
}

# revoke_bot_tokens revokes the bot's active tokens named NAME, left by
# earlier runs.
revoke_bot_tokens() {
  local bot_id=$1 name=$2 id
  for id in $(call_api GET "/personal_access_tokens?user_id=$bot_id&state=active&search=$name" |
    jq -r --arg name "$name" '.[] | select(.name == $name) | .id'); do
    call_api DELETE "/personal_access_tokens/$id" >/dev/null
  done
}

# create_git_token prints a new legacy token for git clone and push.
create_git_token() {
  local bot_id=$1
  revoke_bot_tokens "$bot_id" "$GIT_TOKEN_NAME"
  call_api POST "/users/$bot_id/personal_access_tokens" \
    --data-urlencode "name=$GIT_TOKEN_NAME" \
    --data 'scopes[]=read_repository' --data 'scopes[]=write_repository' | jq -r .token
}

# create_mcp_token prints a new fine-grained token for the GitLab MCP server,
# which rejects legacy tokens. The UI cannot make one for a service account.
create_mcp_token() {
  local bot_id=$1
  revoke_bot_tokens "$bot_id" "$MCP_TOKEN_NAME"
  call_api POST "/users/$bot_id/personal_access_tokens" -H 'Content-Type: application/json' \
    --data "$(jq -n --arg name "$MCP_TOKEN_NAME" --argjson scopes "$MCP_TOKEN_SCOPES" \
      '{name: $name, granular_scopes: $scopes}')" | jq -r .token
}

# find_or_create_project prints the ID of root/PROJECT_NAME, creating it
# (with a README, so there is a branch to clone) if it does not exist.
find_or_create_project() {
  local id
  id=$(call_api GET "/projects?owned=true&search=$PROJECT_NAME" |
    jq -r --arg path "root/$PROJECT_NAME" '.[] | select(.path_with_namespace == $path) | .id')
  if [[ -z $id ]]; then
    echo "Creating project root/$PROJECT_NAME..." >&2
    id=$(call_api POST /projects --data-urlencode "name=$PROJECT_NAME" --data initialize_with_readme=true | jq -r .id)
  fi
  echo "$id"
}

# add_bot_to_project makes the bot a Developer of the project, unless it is
# already a member.
add_bot_to_project() {
  local project_id=$1 bot_id=$2
  if call_api GET "/projects/$project_id/members" | jq -e --argjson id "$bot_id" 'any(.[]; .id == $id)' >/dev/null; then
    return
  fi
  echo "Adding @$BOT_USERNAME to root/$PROJECT_NAME as a Developer..."
  call_api POST "/projects/$project_id/members" --data "user_id=$bot_id" --data access_level=30 >/dev/null
}

# allow_local_webhooks lets webhooks reach the host, which GitLab blocks by
# default as a local network address.
allow_local_webhooks() {
  call_api PUT /application/settings --data allow_local_requests_from_web_hooks_and_services=true >/dev/null
}

# save_webhook adds the project webhook, or updates the one already pointing
# at WEBHOOK_URL so its secret matches.
save_webhook() {
  local project_id=$1 secret=$2 hook_id
  local settings=(
    --data-urlencode "url=$WEBHOOK_URL" --data-urlencode "token=$secret"
    --data push_events=false
    --data issues_events=true --data confidential_issues_events=true
    --data note_events=true --data confidential_note_events=true
    --data merge_requests_events=true
  )
  hook_id=$(call_api GET "/projects/$project_id/hooks" |
    jq -r --arg url "$WEBHOOK_URL" '.[] | select(.url == $url) | .id' | head -1)
  if [[ -n $hook_id ]]; then
    call_api PUT "/projects/$project_id/hooks/$hook_id" "${settings[@]}" >/dev/null
  else
    echo "Adding the webhook to root/$PROJECT_NAME..."
    call_api POST "/projects/$project_id/hooks" "${settings[@]}" >/dev/null
  fi
}

# read_env_var prints KEY's value in .env, or nothing.
read_env_var() {
  sed -n "s/^$1=//p" .env | head -1
}

# set_env_var sets KEY to VALUE in .env, adding the line if it is missing.
set_env_var() {
  local key=$1 value=$2 tmp
  tmp=$(mktemp)
  awk -v key="$key" -v value="$value" '
    index($0, key "=") == 1 { print key "=" value; found = 1; next }
    { print }
    END { if (!found) print key "=" value }
  ' .env >"$tmp"
  mv "$tmp" .env
}

main() {
  check_gitlab_host
  start_gitlab
  print_root_password
  create_admin_token

  local bot_id project_id git_token mcp_token secret
  bot_id=$(find_or_create_bot)
  echo "Creating tokens for @$BOT_USERNAME..."
  git_token=$(create_git_token "$bot_id")
  mcp_token=$(create_mcp_token "$bot_id")

  project_id=$(find_or_create_project)
  add_bot_to_project "$project_id" "$bot_id"

  if [[ ! -f .env ]]; then
    cp .env.example .env
    chmod 600 .env
  fi
  secret=$(read_env_var WEBHOOK_SECRET)
  if [[ -z $secret ]]; then
    secret=$(openssl rand -hex 32)
  fi
  allow_local_webhooks
  save_webhook "$project_id" "$secret"

  set_env_var GITLAB_URL "$GITLAB_URL"
  set_env_var BOT_USERNAME "$BOT_USERNAME"
  set_env_var GITLAB_TOKEN "$git_token"
  set_env_var GITLAB_MCP_TOKEN "$mcp_token"
  set_env_var WEBHOOK_SECRET "$secret"

  echo
  echo "Done. GitLab is at $GITLAB_URL/root/$PROJECT_NAME and .env has the bot's tokens."
  echo "Set ANTHROPIC_API_KEY or CLAUDE_CODE_OAUTH_TOKEN in .env if you haven't, then run:"
  echo "  set -a; source .env; set +a; bazel run //cmd/claude-copilot"
}

main "$@"
