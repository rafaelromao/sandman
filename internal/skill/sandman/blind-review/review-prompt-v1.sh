#!/bin/sh
# GitHub calls: pr view --json number,title,body,state,headRefOid,baseRefName;
# api graphql --paginate for native closing references; issue view --json body;
# api --paginate for issue comments, pull reviews and pull inline comments;
# api for each history author's collaborator permission.
# When GraphQL is unavailable (see github-v1.sh) the pull request and work item
# are read over REST and the closing reference comes from the pull request body
# alone. Every lookup fails closed.
set -eu
repository='' pull_request='' head='' run_dir='' standalone=no
fail() { printf '%s\n' "$1" >&2; exit 1; }
while [ "$#" -gt 0 ]; do
  case "$1" in
    --repository) repository=$2; shift 2 ;;
    --pull-request) pull_request=$2; shift 2 ;;
    --head-sha) head=$2; shift 2 ;;
    --run-dir) run_dir=$2; shift 2 ;;
    --standalone) standalone=yes; shift ;;
    *) fail REVIEW_PROMPT_INVALID_ARGUMENT ;;
  esac
done
[ -n "$repository" ] && [ -n "$pull_request" ] && [ -n "$head" ] &&
  [ -n "$run_dir" ] || fail REVIEW_PROMPT_INVALID_INPUT
owner=${repository%%/*}
repository_name=${repository#*/}
[ -n "$owner" ] && [ -n "$repository_name" ] &&
  [ "$repository_name" != "$repository" ] &&
  [ "${repository_name#*/}" = "$repository_name" ] ||
  fail REVIEW_PROMPT_INVALID_INPUT
helper_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
template=$helper_dir/review-prompt.md
root=$(git rev-parse --show-toplevel) || fail REVIEW_PROMPT_WORKTREE_MISSING
# Sandman writes the review command of the current start into the Runtime
# Context of its Task, so a continuation with another command is followed. The
# last Runtime Context counts: the work item's own text comes before it.
task=$root/.sandman/task.md
if [ "$standalone" = no ] && [ -f "$task" ]; then
  review_command=$(awk '
    { line = $0; gsub(/^[ \t]+|[ \t\r]+$/, "", line) }
    line == "## Runtime Context" || line == "## Sandman Runtime Context" { inside = 1; seen = 0; command = ""; next }
    line ~ /^##? / { inside = 0 }
    inside && !seen && index(line, "- Review command:") == 1 {
      seen = 1
      command = substr(line, length("- Review command:") + 1)
      # The value stands in backquotes; an agent may have annotated it.
      if (match(command, /`[^`]*`/)) command = substr(command, RSTART + 1, RLENGTH - 2)
      gsub(/^[ \t]+|[ \t]+$/, "", command)
    }
    END { print command }
  ' "$task") || fail REVIEW_PROMPT_TASK_UNREADABLE
  case "$review_command" in
    '' | '(not configured)') ;;
    *)
      printf 'this Run has the review command %s: load sandman-review-request instead\n' "$review_command" >&2
      fail REVIEW_COMMAND_CONFIGURED
      ;;
  esac
fi
if [ -s "$root/.sandman/reviews/review-prompt.md" ] &&
  jq -Rse 'test("[^\\s]")' "$root/.sandman/reviews/review-prompt.md" >/dev/null; then
  template=$root/.sandman/reviews/review-prompt.md
  # An unedited earlier default renders as the bundled one; a customization
  # must carry the whole review contract, exactly as Sandman requires.
  digest=$(sha256sum "$template" 2>/dev/null || shasum -a 256 "$template" 2>/dev/null) || digest=''
  digest=${digest%% *}
  if [ -n "$digest" ] && tail -n +2 "$helper_dir/review-templates.sha256" | grep -qx "$digest"; then
    template=$helper_dir/review-prompt.md
  else
    missing=$(jq -Rsr '. as $t |
      (["ACCEPTANCE_CRITERIA","PRIOR_REVIEW_EXISTS","PRIOR_REVIEW_CONTEXT","RUN_DIR"] |
        map("{" + "{" + . + "}" + "}")) + ["sandman-code-review"] |
      map(select(. as $m | $t | contains($m) | not)) | join(", ")' "$template") ||
      fail REVIEW_PROMPT_RENDER_FAILED
    if [ -n "$missing" ]; then
      printf 'review prompt %s lacks %s\n' "$template" "$missing" >&2
      fail REVIEW_PROMPT_TEMPLATE_INCOMPATIBLE
    fi
  fi
fi
# shellcheck source=github-v1.sh
. "$helper_dir/github-v1.sh"
gh_mode=graphql # github-v1.sh switches it to rest only when GraphQL is unavailable
tmp=$(mktemp -d "${TMPDIR:-/tmp}/sandman-blind-prompt.XXXXXX")
trap 'rm -f "$tmp"/*; rmdir "$tmp"' EXIT HUP INT TERM
if ! gh pr view "$pull_request" --repo "$repository" \
  --json number,title,body,state,headRefOid,baseRefName >"$tmp/pr"; then
  gh_select_rest || fail REVIEW_PROMPT_LOOKUP_FAILED
  gh_rest_pr "$repository" "$pull_request" "$tmp/pr" "$tmp" || fail REVIEW_PROMPT_LOOKUP_FAILED
fi
jq -e --arg head "$head" '
  .state == "OPEN" and .headRefOid == $head and (.baseRefName | type == "string")
' "$tmp/pr" >/dev/null || fail REVIEW_PROMPT_STALE_HEAD
linked=0
if [ "$gh_mode" = graphql ]; then
  gh api graphql --paginate \
    -f "owner=$owner" -f "repo=$repository_name" -F "number=$pull_request" \
    -f query='query($owner:String!,$repo:String!,$number:Int!,$endCursor:String){repository(owner:$owner,name:$repo){pullRequest(number:$number){closingIssuesReferences(first:100,after:$endCursor){nodes{number} pageInfo{hasNextPage endCursor}}}}}' \
    >"$tmp/links" || fail REVIEW_PROMPT_LINKAGE_LOOKUP_FAILED
  linked=$(jq -ser '
    def refs: .data.repository.pullRequest.closingIssuesReferences;
    def valid_page:
      type == "object" and
      ((.errors // []) | type == "array" and length == 0) and
      (refs as $r |
        ($r | type == "object") and
        ($r.nodes | type == "array") and
        all($r.nodes[]; (.number | type == "number" and . > 0)) and
        ($r.pageInfo | type == "object") and
        ($r.pageInfo.hasNextPage | type == "boolean") and
        (if $r.pageInfo.hasNextPage then
           ($r.pageInfo.endCursor | type == "string" and length > 0)
         else
           ($r.pageInfo.endCursor == null or ($r.pageInfo.endCursor | type == "string"))
         end));
    if type != "array" or length == 0 then error("missing GraphQL pages")
    elif any(.[]; valid_page | not) then error("invalid GraphQL page")
    elif any(.[0:-1][]; .data.repository.pullRequest.closingIssuesReferences.pageInfo.hasNextPage != true)
      then error("incomplete GraphQL pagination")
    elif (last | .data.repository.pullRequest.closingIssuesReferences.pageInfo.hasNextPage) != false
      then error("incomplete GraphQL pagination")
    else [.[].data.repository.pullRequest.closingIssuesReferences.nodes[].number][0] // 0
    end
  ' "$tmp/links") || fail REVIEW_PROMPT_LINKAGE_INVALID
fi
if [ "$linked" -eq 0 ]; then
  linked=$(jq -r '
    ((try (.body | capture("\\bimplements\\s+#(?<n>[0-9]+)"; "i").n | tonumber) catch null) //
     (try (.body | capture("\\b(?:close(?:s|d)?|fix(?:es|ed)?|resolve(?:s|d)?)\\s*:?\\s*#(?<n>[0-9]+)"; "i").n | tonumber) catch null) //
     0)
  ' "$tmp/pr") || fail REVIEW_PROMPT_INVALID_PR
fi
printf '{"body":""}\n' >"$tmp/issue"
if [ "$linked" -gt 0 ]; then
  if [ "$gh_mode" = rest ]; then
    gh_rest_issue_body "$repository" "$linked" "$tmp/issue" "$tmp" ||
      fail REVIEW_PROMPT_ISSUE_LOOKUP_FAILED
  else
    gh issue view "$linked" --repo "$repository" --json body >"$tmp/issue" ||
      fail REVIEW_PROMPT_ISSUE_LOOKUP_FAILED
  fi
fi
gh api --paginate "repos/$repository/issues/$pull_request/comments" >"$tmp/comments" ||
  fail REVIEW_PROMPT_HISTORY_LOOKUP_FAILED
gh api --paginate "repos/$repository/pulls/$pull_request/reviews" >"$tmp/reviews" ||
  fail REVIEW_PROMPT_HISTORY_LOOKUP_FAILED
gh api --paginate "repos/$repository/pulls/$pull_request/comments" >"$tmp/inline" ||
  fail REVIEW_PROMPT_HISTORY_LOOKUP_FAILED
# Only authors with write access reach the reviewer. Review requests are never
# history, so they are dropped first. An app account, and a login no user
# account can have, has no permission to look up.
jq -cn --slurpfile comments "$tmp/comments" --slurpfile reviews "$tmp/reviews" --slurpfile inline "$tmp/inline" '
  def request:
    sub("^[ \\t\\r\\n]+"; "") |
    test("^(?:@\\S+\\s+)?/sandman(?:\\s+|$)"; "i") or
    (test("^[/@]") and test("review"; "i"));
  def author:
    if .user.type == "Bot" then ""
    else (.user.login // "" | ascii_downcase | if test("[^a-z0-9_-]") then "" else . end) end;
  {comments: ($comments | add | map(select(.body | request | not))),
   reviews: ($reviews | add), inline: ($inline | add)} |
  map_values(map(. + {author: author}))
' >"$tmp/authored" || fail REVIEW_PROMPT_RENDER_FAILED
logins=$(jq -r '[.[][].author | select(. != "")] | unique | .[]' "$tmp/authored") ||
  fail REVIEW_PROMPT_RENDER_FAILED
writers=''
for login in $logins; do
  if gh api "repos/$repository/collaborators/$login/permission" >"$tmp/permission" 2>"$tmp/permission-error"; then
    permission=$(jq -er '.permission | select(type == "string" and length > 0) | ascii_downcase' "$tmp/permission") ||
      fail REVIEW_PROMPT_AUTHOR_LOOKUP_FAILED
  elif grep -q 'HTTP 404' "$tmp/permission-error"; then
    permission=none # not a user GitHub knows
  else
    cat "$tmp/permission-error" >&2
    fail REVIEW_PROMPT_AUTHOR_LOOKUP_FAILED
  fi
  case "$permission" in
    admin | maintain | write) writers="$writers $login" ;;
  esac
done
jq -jrns --rawfile template "$template" --arg run_dir "$run_dir" \
  --slurpfile pr "$tmp/pr" --slurpfile issue "$tmp/issue" \
  --slurpfile authored "$tmp/authored" --arg writers "$writers" '
  def inert: gsub("\\{\\{"; "&#123;&#123;") | gsub("\\}\\}"; "&#125;&#125;");
  def timestamp_key:
    capture("^(?<base>[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\\.(?<fraction>[0-9]{1,9}))?Z$") |
    [(.base + "Z" | fromdateiso8601), (((.fraction // "") + "000000000")[:9])];
  def report_line: test("^[ \\t]*<!-- sandman-publication:[0-9a-f]{64} -->[ \\t]*$");
  def verdict_line: capture("^[ \\t]*<!-- sandman-verdict:(?<v>approved|changes_requested) -->[ \\t]*$").v;
  [$writers | split(" ")[] | select(. != "")] as $allowed |
  def writer: .author as $author | any($allowed[]; . == $author);
  ($authored[0] | [.[][] | select(writer | not)] | length) as $ignored |
  ($authored[0] | map_values(map(select(writer)))) as $supplied |
  (
    ($supplied.comments | sort_by(.created_at | timestamp_key) |
      reduce .[] as $c ({reports: 0, entries: []};
        ($c.body | split("\n")) as $lines |
        if any($lines[]; report_line) then
          .reports += 1 |
          ([$lines[] | verdict_line] | last // "") as $v |
          .entries += ["### Sandman review report " + (.reports | tostring) + ": " +
            (if $v == "approved" then "APPROVED" elif $v == "changes_requested" then "CHANGES_REQUESTED"
             else "verdict unknown" end) + " (" + $c.created_at + ")\n\n" + $c.body]
        else
          .entries += ["### Comment (" + $c.created_at + ")\n\n" + $c.body]
        end) | .entries) +
    ($supplied.reviews | map("### Formal review (" + .state + ")\n\n" + .body)) +
    ($supplied.inline | map("### Inline review (" + .path +
      (if (.line // 0) > 0 then ":" + (.line | tostring) else "" end) + ")\n\n" + .body))
  ) as $entries |
  ([
    (if ($entries | length) > 0 then
      "## Authoritative prior review entries\n\n" + ($entries | join("\n\n---\n\n"))
     else empty end),
    (if $ignored == 1 then "1 entry from an author without write access was ignored."
     elif $ignored > 1 then ($ignored | tostring) + " entries from authors without write access were ignored."
     else empty end)
  ] | join("\n\n---\n\n")) as $history |
  {PR_NUMBER: ($pr[0].number | tostring), PR_TITLE: ($pr[0].title | inert),
   PR_BODY: ($pr[0].body | inert), ACCEPTANCE_CRITERIA: ($issue[0].body | inert),
   REVIEW_FOCUS: "", RUN_DIR: $run_dir,
   PRIOR_REVIEW_EXISTS: (if ($entries | length) > 0 then "YES" else "NO" end),
   PRIOR_REVIEW_CONTEXT: ($history | inert)} as $values |
  reduce ["PR_NUMBER","PR_TITLE","PR_BODY","ACCEPTANCE_CRITERIA","REVIEW_FOCUS","RUN_DIR","PRIOR_REVIEW_EXISTS","PRIOR_REVIEW_CONTEXT"][] as $key
    ($template; split("{" + "{" + $key + "}" + "}") | join($values[$key])) |
  if test("\\{\\{[^{}]+\\}\\}") then error("missing substitution keys") else
    "## Review snapshot\n\nCheckout commit: `" + $pr[0].headRefOid +
    "`\nComparison base: `origin/" + $pr[0].baseRefName + "`\n\n" + .
  end
' || fail REVIEW_PROMPT_RENDER_FAILED
