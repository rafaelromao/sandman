#!/bin/sh

# review-observe-v1 gathers the response surfaces without deciding whether a
# response is approval, requested changes, or actionable feedback. A response
# enters the classification only when its author has write access to the
# repository; every other response is listed, without its body, in
# classification.ignored_responses.

set -u

request_file=
late_approval_only=false
while [ "$#" -gt 0 ]; do
	case "$1" in
		--request-file)
			[ "$#" -ge 2 ] || exit 2
			request_file=$2
			shift 2
			;;
		--late-approval-only)
			late_approval_only=true
			shift
			;;
		*)
			exit 2
			;;
	esac
done

if [ -z "$request_file" ] || [ ! -f "$request_file" ]; then
	exit 2
fi

request_json=$(jq -c . "$request_file" 2>/dev/null) || exit 2
repository=$(printf '%s\n' "$request_json" | jq -r '.repository')
pull_request=$(printf '%s\n' "$request_json" | jq -r '.pull_request')
head_sha=$(printf '%s\n' "$request_json" | jq -r '.head_sha')
trigger_id=$(printf '%s\n' "$request_json" | jq -r '.trigger_id')
trigger_prefix=$(printf '%s\n' "$request_json" | jq -r '.trigger_prefix')
trigger_created_at=$(printf '%s\n' "$request_json" | jq -r '.trigger_created_at')

if ! printf '%s\n' "$request_json" | jq -e '
	.protocol == "review-wait/v1" and
	type == "object" and
	(.repository | type == "string" and length > 0) and
	(.pull_request | type == "number" and floor == . and . > 0) and
	(.head_sha | type == "string" and length > 0) and
	(.trigger_id | type == "string" and length > 0) and
	(.trigger_prefix | type == "string" and length > 0) and
	(.trigger_created_at | type == "string" and length > 0) and
	(.confirmed_at | type == "string" and length > 0) and
	(.started_at | type == "string" and length > 0) and
	(.deadline_at | type == "string" and length > 0) and
	((.started_unix_seconds // (.deadline_unix_seconds - .effective_timeout_seconds)) | type == "number" and floor == . and . >= 0) and
	(.effective_timeout_seconds | type == "number" and floor == . and . > 0) and
	(.deadline_at | type == "string" and length > 0) and
	(.deadline_unix_seconds | type == "number" and floor == . and . > 0) and
	(.poll_plan | type == "array" and length > 0 and all(.[]; type == "number" and floor == . and . >= 0)) and
	(.deadline_unix_seconds == ((.started_unix_seconds // (.deadline_unix_seconds - .effective_timeout_seconds)) + .effective_timeout_seconds))
' >/dev/null 2>&1
then
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"request-envelope-invalid",snapshot:null}'
	exit 0
fi

request_deadline=$(printf '%s\n' "$request_json" | jq -r '.deadline_unix_seconds')
clock=${SANDMAN_REVIEW_WAIT_CLOCK:-}

now() {
	if [ -n "$clock" ]; then
		sh "$clock"
	else
		date +%s
	fi
}

sha256_stdin() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 | awk '{print $1}'
	else
		return 1
	fi
}

emit_timed_out() {
	observed_head_sha=${1:-}
	jq -cn --arg observed_head_sha "$observed_head_sha" \
		'{state:"timed_out",observed_head_sha:$observed_head_sha,reason:"request-deadline-exhausted",snapshot:null}'
}

check_before_operation() {
	[ "$late_approval_only" = true ] && return 0
	operation_now=$(now 2>/dev/null) || return 125
	case "$operation_now" in
		''|*[!0-9]*) return 125 ;;
	esac
	[ "$operation_now" -lt "$request_deadline" ] || return 124
}

check_deadline_or_exit() {
	check_before_operation
	check_status=$?
	case "$check_status" in
		0) return 0 ;;
		124)
			emit_timed_out "${1:-}"
			exit 0
			;;
		*)
			jq -cn '{state:"unavailable",observed_head_sha:"",reason:"clock-unavailable",snapshot:null}'
			exit 0
			;;
	esac
}

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/sandman-review-observe.XXXXXX") || exit 2
trap 'rm -rf "$tmp_dir"' EXIT HUP INT TERM
view_file=$tmp_dir/view.json
publication_comments_file=$tmp_dir/publication-comments.json
reviews_file=$tmp_dir/reviews.json
inline_file=$tmp_dir/inline.json
authors_file=$tmp_dir/authors.json
permission_file=$tmp_dir/permission.json
permission_error_file=$tmp_dir/permission.err

check_deadline_or_exit
if ! gh pr view "$pull_request" --repo "$repository" --json headRefOid,comments,reviewDecision,mergeStateStatus >"$view_file" 2>/dev/null; then
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"pull-request-view-failed",snapshot:null}'
	exit 0
fi

observed_head=$(jq -r '.headRefOid // ""' "$view_file")
check_deadline_or_exit "$observed_head"
if ! gh api "repos/$repository/pulls/$pull_request/reviews" --paginate >"$reviews_file" 2>/dev/null; then
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"formal-reviews-unavailable",snapshot:null}'
	exit 0
fi

check_deadline_or_exit "$observed_head"
if ! gh api "repos/$repository/pulls/$pull_request/comments" --paginate >"$inline_file" 2>/dev/null; then
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"inline-comments-unavailable",snapshot:null}'
	exit 0
fi

if ! jq -e '
	type == "object" and
	(.headRefOid | type == "string" and length > 0) and
	(.comments | type == "array") and
	all(.comments[]; type == "object")
' "$view_file" >/dev/null 2>&1
then
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"pull-request-view-invalid",snapshot:null}'
	exit 0
fi

if [ "$observed_head" != "$head_sha" ]; then
	jq -cn --arg observed_head_sha "$observed_head" \
		'{state:"unavailable",observed_head_sha:$observed_head_sha,reason:"head-mismatch",snapshot:null}'
	exit 0
fi

if ! jq -e --arg trigger_id "$trigger_id" --arg prefix "$trigger_prefix" --arg created_at "$trigger_created_at" '
	def confirmed_trigger:
		((.url // "") == $trigger_id) or ((.id | tostring) == $trigger_id) or
		(($trigger_id | test("^[0-9]+$")) and ((.url // "") | endswith("#issuecomment-" + $trigger_id)));
	any(.comments[]?;
		confirmed_trigger and
		((.body // "") | startswith($prefix)) and
		((.createdAt // .created_at // "") == $created_at))
' "$view_file" >/dev/null 2>&1
then
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"confirmed-trigger-not-found",snapshot:null}'
	exit 0
fi

# The review daemon binds its report to the numeric trigger comment ID, the
# trigger revision timestamp, and the reviewed head. The GitHub CLI view exposes
# an issue-comment node ID and may omit updatedAt, so use the REST issue-comment
# record when a daemon publication needs to be validated. If that read fails,
# publication_identity stays empty and the daemon publication fails closed;
# ordinary human approval prose remains eligible.
publication_comments_json='[]'
has_daemon_publication=false
if [ "$late_approval_only" = true ] && jq -e '
	any(.comments[]?; ((.body // "") | test("(?m)^[ \\t]*<!-- sandman-publication:[0-9a-f]{64} -->[ \\t]*$")))
' "$view_file" >/dev/null 2>&1; then
	has_daemon_publication=true
	if gh api "repos/$repository/issues/$pull_request/comments" --paginate >"$publication_comments_file" 2>/dev/null; then
		publication_comments_json=$(jq -s '
			if length > 0 and all(.[]; type == "array" and all(.[]; type == "object")) then add
			else error("issue comments must be arrays of objects") end
		' "$publication_comments_file" 2>/dev/null) || publication_comments_json='[]'
	fi
fi

publication_trigger_key=
if [ "$has_daemon_publication" = true ]; then
	publication_trigger_key=$(jq -ner --arg trigger_id "$trigger_id" --arg prefix "$trigger_prefix" --arg created_at "$trigger_created_at" --argjson issue_comments "$publication_comments_json" '
	def numeric_comment_id:
		if ((.url? // "") | test("#issuecomment-[0-9]+$")) then
			(.url | capture("#issuecomment-(?<id>[0-9]+)$").id)
		elif ((.html_url? // "") | test("#issuecomment-[0-9]+$")) then
			(.html_url | capture("#issuecomment-(?<id>[0-9]+)$").id)
		elif (.id? | type) == "number" then (.id | tostring)
		elif (.id? | type) == "string" and (.id | test("^[0-9]+$")) then .id
		else "" end;
	def timestamp_nanos:
		if type != "string" or (test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]{1,9})?Z$") | not) then null
		else
			capture("^(?<base>[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\\.(?<fraction>[0-9]{1,9}))?Z$") as $parts |
			(try (($parts.base + "Z") | fromdateiso8601) catch null) as $seconds |
			if $seconds == null then null else ($seconds | tostring) + (((($parts.fraction // "") + "000000000")[0:9])) end
		end;
	def requested_numeric_id:
		if ($trigger_id | test("#issuecomment-[0-9]+$")) then ($trigger_id | capture("#issuecomment-(?<id>[0-9]+)$").id)
		elif ($trigger_id | test("^[0-9]+$")) then $trigger_id
		else "" end;
	[
		$issue_comments[]
		| select(
			(numeric_comment_id) as $id | $id != "" and $id == requested_numeric_id
		)
		| select((.body // "") | startswith($prefix))
		| select((.created_at // .createdAt // "") == $created_at)
		| . as $trigger
		| ($trigger | numeric_comment_id) as $id
		| ([$trigger.updated_at, $trigger.updatedAt] | map(select(type == "string" and length > 0)) | first // "" | timestamp_nanos) as $revision
		| select($id != "")
		| if $revision == null then $id else $id + "@" + $revision end
	] | if length == 1 then .[0] else error("confirmed trigger revision is ambiguous") end
' 2>/dev/null) || publication_trigger_key=
fi
publication_identity=
if [ -n "$publication_trigger_key" ]; then
	head_sha_lower=$(printf '%s\n' "$head_sha" | jq -Rr 'ascii_downcase')
	publication_hash=$(printf '%s\000%s' "$publication_trigger_key" "$head_sha_lower" | sha256_stdin 2>/dev/null) || publication_hash=
	case "$publication_hash" in
		*[!0-9a-f]*|'') publication_hash= ;;
	esac
	if [ "${#publication_hash}" -eq 64 ]; then
		publication_identity="<!-- sandman-publication:$publication_hash -->"
	fi
fi

reviews_json=$(jq -s 'if length > 0 and all(.[]; type == "array" and all(.[]; type == "object")) then add else error("formal reviews must be arrays of objects") end' "$reviews_file" 2>/dev/null) || {
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"formal-reviews-invalid",snapshot:null}'
	exit 0
}
inline_json=$(jq -s 'if length > 0 and all(.[]; type == "array" and all(.[]; type == "object")) then add else error("inline comments must be arrays of objects") end' "$inline_file" 2>/dev/null) || {
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"inline-comments-invalid",snapshot:null}'
	exit 0
}

late_observation_now=$(now 2>/dev/null) || {
	jq -cn '{state:"unavailable",observed_head_sha:"",reason:"clock-unavailable",snapshot:null}'
	exit 0
}
case "$late_observation_now" in
	''|*[!0-9]*)
		jq -cn '{state:"unavailable",observed_head_sha:"",reason:"clock-invalid",snapshot:null}'
		exit 0
	;;
esac

request_deadline_at=$(printf '%s\n' "$request_json" | jq -r '.deadline_at // ""')
request_deadline_unix=$(printf '%s\n' "$request_json" | jq -r '.deadline_unix_seconds // 0')

# The classification runs twice. The candidates phase lists the in-window
# responses and the authors whose repository permission must be read; the
# classify phase keeps a response only when its author has write access.
classification_program='
	def numeric_comment_id:
		if ((.url? // "") | type) == "string" and ((.url? // "") | test("#issuecomment-[0-9]+$")) then (.url | capture("#issuecomment-(?<id>[0-9]+)$").id)
		elif (.id? | type) == "number" then (.id | tostring)
		elif (.id? | type) == "string" and (.id | test("^[0-9]+$")) then .id
		else "" end;
	def response_author($source):
		if $source == "top_level" then ($authors[numeric_comment_id] // null)
		elif (.user? | type) == "object" then {login: (.user.login // ""), type: (.user.type // "")}
		else null end;
	def author_permission($author):
		if $author == null or (($author.login // "") | type) != "string" or ($author.login | length) == 0 then "unknown"
		elif ($author.type // "") == "Bot" then "none"
		else ($permissions[$author.login | ascii_downcase] // "unknown") end;
	def writer: . == "admin" or . == "maintain" or . == "write";
	def judge($source):
		(response_author($source)) as $author |
		(($author.login? // "") | if type == "string" then . else "" end) as $login |
		{record: (.author = $login), author: $login, permission: author_permission($author)};
	def ignored_response:
		{source: .record.source, id: .record.id, author: .author, permission: .permission, response_timestamp: .record.response_timestamp};
	def event_timestamp($source):
		if $source == "top_level" then (.createdAt // .created_at // "")
		elif $source == "formal_review" then (.submitted_at // .submittedAt // .created_at // .createdAt // "")
		elif $source == "inline_comment" then (.created_at // .createdAt // "")
		else "" end;
	def timestamp_parts:
		if type != "string" or (test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]{1,9})?Z$") | not) then
			null
		else
			capture("^(?<base>[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\\.(?<fraction>[0-9]{1,9}))?Z$") as $parts |
			(try (($parts.base + "Z") | fromdateiso8601) catch null) as $epoch |
			if $epoch == null or (($epoch | todateiso8601) != ($parts.base + "Z")) then
				null
			else
				{epoch: $epoch, key: ($parts.base + "." + (((($parts.fraction // "") + "000000000")[0:9])) + "Z")}
			end
		end;
	def parsed_event_timestamp($source):
		event_timestamp($source) | timestamp_parts;
	def review_state:
		if (.state? | type) == "string" then (.state | ascii_upcase) else "" end;
	def body:
		if (.body? | type) == "string" then .body else "" end;
	def body_publication_identity:
		[split("\n")[] | select(test("\\S"))] as $lines |
		if ($lines | length) == 0 then null
		else
			$lines[-1] as $last |
			if ($last | test("^[ \\t]*<!-- sandman-publication:[0-9a-f]{64} -->[ \\t]*$")) then
				$last | capture("^[ \\t]*<!-- sandman-publication:(?<digest>[0-9a-f]{64}) -->[ \\t]*$").digest
			else null end
		end;
	def event_id:
		if (.id? | type) == "string" then (if (.id | length) > 0 then .id else "" end)
		elif (.id? | type) == "number" then (.id | tostring)
		else "" end;
	def confirmed_trigger:
		((.url // "") == $trigger_id) or ((.id | tostring) == $trigger_id) or
		(($trigger_id | test("^[0-9]+$")) and ((.url // "") | endswith("#issuecomment-" + $trigger_id)));
	def require_event_id:
		event_id as $id | if $id == "" then error("missing event id") else .id = $id end;
	def commit_id:
		if (.commit_id? | type) == "string" then .commit_id
		elif (.commitId? | type) == "string" then .commitId
		else "" end;
	def head_status($head):
		(commit_id) as $commit |
		if $commit == "" then "unknown"
		elif $commit == $head then "current"
		else "stale" end;
	def in_window($start; $window_end; $deadline; $source):
		(parsed_event_timestamp($source)) as $event |
		if $event == null then false
		elif $late_approval_only then
			$event.key > $start and
			$event.epoch <= $late_observation_now and
			($source != "inline_comment" or $event.key <= $deadline) and
			($window_end == null or $event.key < $window_end)
		else
			$event.key > $start and
			$event.key <= $deadline and
			($window_end == null or $event.key < $window_end)
		end;
	def with_metadata($source; $head):
		(parsed_event_timestamp($source)) as $event |
		require_event_id |
		.id = event_id |
		.source = $source |
		.response_timestamp = (parsed_event_timestamp($source) | .key) |
		.head_status = (if $source == "top_level" then "current" else head_status($head) end) |
		if $source == "top_level" then
			if $late_approval_only then
				(body | body_publication_identity) as $publication |
				.publication_status = (if $publication == null then "unpublished" elif "<!-- sandman-publication:" + $publication + " -->" == $publication_identity then "matched" else "mismatched" end)
			else .publication_status = "not_checked" end
		else . end |
		if $late_approval_only and $event.key > (($deadline_unix_seconds | todateiso8601) | sub("Z$"; ".000000000Z")) then .late_approval = true else . end;

	($trigger_created_at | timestamp_parts) as $trigger_parts |
	(($deadline_unix_seconds | todateiso8601) | sub("Z$"; ".000000000Z")) as $deadline_key |
	if $trigger_parts == null or $deadline_key < $trigger_parts.key then
		error("invalid request timing")
	else
		($trigger_parts.key) as $trigger_time |
		($view[0].comments) as $comments |
		[
			$comments[]
			| select((body | startswith($trigger_prefix)))
			| (parsed_event_timestamp("top_level")) as $event
			| if $event == null then error("invalid next trigger timestamp")
			  else
				select((confirmed_trigger | not) or event_timestamp("top_level") != $trigger_created_at)
				| select($event.key >= $trigger_time)
				| if $event.key == $trigger_time then error("ambiguous trigger boundary")
				  else
					require_event_id
					| {id: event_id, url: (if (.url? | type) == "string" then .url else "" end), body: body, created_at: $event.key, _timestamp: $event.key}
				  end
			  end
		] | sort_by(._timestamp) | .[0] as $next_trigger_record |
		($next_trigger_record._timestamp // null) as $next_trigger_time |
		($next_trigger_record | if . == null then null else del(._timestamp) end) as $next_trigger |
		[
			$comments[]
			| select((.body? | type) == "string")
			| select(in_window($trigger_time; $next_trigger_time; $deadline_key; "top_level"))
			| select((body | startswith($trigger_prefix)) | not)
			| with_metadata("top_level"; $head_sha)
			| select(($late_approval_only | not) or .publication_status != "mismatched")
		] as $top_level_candidates |
		[
			$reviews[]
			| select(review_state == "COMMENTED" or review_state == "APPROVED" or review_state == "CHANGES_REQUESTED")
			| select(in_window($trigger_time; $next_trigger_time; $deadline_key; "formal_review"))
			| with_metadata("formal_review"; $head_sha)
		] as $formal_candidates |
		[
			$inline[]
			| select(in_window($trigger_time; $next_trigger_time; $deadline_key; "inline_comment"))
			| with_metadata("inline_comment"; $head_sha)
		] as $inline_candidates |
		if $phase == "candidates" then
			{
				top_level_ids: ([$top_level_candidates[] | numeric_comment_id | select(length > 0)] | unique),
				logins: ([($formal_candidates[] | response_author("formal_review")), ($inline_candidates[] | response_author("inline_comment"))]
					| map(select(. != null and .type != "Bot") | .login | select(type == "string" and length > 0) | ascii_downcase) | unique)
			}
		else
		[$top_level_candidates[] | judge("top_level")] as $top_level_judged |
		[$formal_candidates[] | judge("formal_review")] as $formal_judged |
		[$inline_candidates[] | judge("inline_comment")] as $inline_judged |
		([$top_level_judged[], $formal_judged[], $inline_judged[]] | map(select(.permission | writer | not) | ignored_response) | sort_by(.response_timestamp)) as $ignored_responses |
		[$top_level_judged[] | select(.permission | writer) | .record] as $top_level |
		[$formal_judged[] | select(.permission | writer) | .record] as $formal_reviews |
		[$inline_judged[] | select(.permission | writer) | .record] as $inline_comments |
		({top_level: ($top_level | length), formal_reviews: ($formal_reviews | length), inline_comments: ($inline_comments | length)}) as $response_counts |
		[
			$formal_reviews[]
			| select(review_state == "CHANGES_REQUESTED")
		] as $requested_changes |
		[
			$formal_reviews[]
			| select(review_state == "APPROVED" and .head_status == "current")
		] as $approval_evidence |
		[
			$formal_reviews[]
			| select(review_state == "APPROVED" and .head_status != "current")
		] as $ambiguous_approvals |
		(if ($requested_changes | length) > 0 then "changes_requested"
			 elif ($approval_evidence | length) > 0 then "approved"
			 elif ($ambiguous_approvals | length) > 0 then "ambiguous"
			 else "none" end) as $formal_decision |
		(if $next_trigger == null then "active" else "superseded" end) as $request_state |
		(if $request_state == "superseded" then "pending"
			 elif ($requested_changes | length) > 0 then "changes_requested"
			 elif ($approval_evidence | length) > 0 then "approved"
			 elif ($ambiguous_approvals | length) > 0 then "pending"
			 elif (($response_counts.top_level + $response_counts.formal_reviews + $response_counts.inline_comments) > 0) then "responded"
			 else "pending" end) as $decision |
		{
			protocol: "review-classification/v1",
			request: {
				repository: $repository,
				pull_request: $pull_request,
				head_sha: $head_sha,
				trigger_id: $trigger_id,
				trigger_prefix: $trigger_prefix,
				trigger_created_at: $trigger_created_at,
				deadline_at: $deadline_at,
				deadline_unix_seconds: $deadline_unix_seconds
			},
			observed_head_sha: $observed_head_sha,
			request_state: $request_state,
			decision: $decision,
			window: {
				start: $trigger_created_at,
				end: (if $next_trigger == null then null else $next_trigger.created_at end),
				deadline_at: $deadline_at,
				deadline_unix_seconds: $deadline_unix_seconds,
				next_trigger: $next_trigger
			},
			response_counts: $response_counts,
			sources: {
				top_level: $top_level,
				formal_reviews: $formal_reviews,
				inline_comments: $inline_comments
			},
			ignored_responses: $ignored_responses,
			author_access: "write",
			formal: {
				decision: $formal_decision,
				approval_evidence: $approval_evidence,
				ambiguous_approval_evidence: $ambiguous_approvals,
				requested_changes: $requested_changes
			},
			boundary_evidence: {
				request: {
					repository: $repository,
					pull_request: $pull_request,
					head_sha: $head_sha,
					trigger_id: $trigger_id,
					trigger_prefix: $trigger_prefix,
					trigger_created_at: $trigger_created_at,
					deadline_at: $deadline_at,
					deadline_unix_seconds: $deadline_unix_seconds
				},
				sources: {top_level: $top_level, formal_reviews: $formal_reviews, inline_comments: $inline_comments}
			}
		}
		end
	end
'

classify() {
	jq -cn \
		--arg repository "$repository" \
		--argjson pull_request "$pull_request" \
		--arg head_sha "$head_sha" \
		--arg observed_head_sha "$observed_head" \
		--arg trigger_id "$trigger_id" \
		--arg trigger_prefix "$trigger_prefix" \
		--arg trigger_created_at "$trigger_created_at" \
		--arg publication_identity "$publication_identity" \
		--arg deadline_at "$request_deadline_at" \
		--argjson deadline_unix_seconds "$request_deadline_unix" \
		--argjson late_approval_only "$late_approval_only" \
		--argjson late_observation_now "$late_observation_now" \
		--argjson reviews "$reviews_json" \
		--argjson inline "$inline_json" \
		--slurpfile view "$view_file" \
		--arg phase "$1" \
		--argjson authors "$authors_json" \
		--argjson permissions "$permissions_json" \
		"$classification_program"
}

classification_failed() {
	jq -cn --arg observed_head_sha "$observed_head" \
		'{state:"unavailable",observed_head_sha:$observed_head_sha,reason:"classification-failed",snapshot:null}'
	exit 0
}

author_unavailable() {
	jq -cn --arg observed_head_sha "$observed_head" \
		'{state:"unavailable",observed_head_sha:$observed_head_sha,reason:"author-permission-unavailable",snapshot:null}'
	exit 0
}

authors_json='{}'
permissions_json='{}'
candidates_json=$(classify candidates) || classification_failed

# Top-level comment authors come from the REST issue-comment list, which
# reports an app's login with its [bot] suffix and its account type.
top_level_ids=$(printf '%s' "$candidates_json" | jq -c '.top_level_ids') || classification_failed
if [ "$(printf '%s' "$top_level_ids" | jq 'length')" -gt 0 ]; then
	check_deadline_or_exit "$observed_head"
	gh api "repos/$repository/issues/$pull_request/comments" --paginate >"$authors_file" 2>/dev/null || author_unavailable
	authors_json=$(jq -sc --argjson ids "$top_level_ids" '
		if length > 0 and all(.[]; type == "array" and all(.[]; type == "object")) then add
		else error("issue comments must be arrays of objects") end
		| map(select((.id | type) == "number" and ((.id | tostring) as $id | $ids | index($id)) != null)
			| {key: (.id | tostring), value: {login: (.user.login // ""), type: (.user.type // "")}})
		| from_entries
	' "$authors_file" 2>/dev/null) || author_unavailable
fi

# Each distinct author is looked up once. An app has no collaborator
# permission, and a login GitHub does not know as a user answers HTTP 404.
logins=$(jq -rn --argjson candidates "$candidates_json" --argjson authors "$authors_json" '
	[$candidates.logins[], ($authors[] | select(.type != "Bot") | .login)]
	| map(select(type == "string" and length > 0) | ascii_downcase) | unique | .[]
') || author_unavailable
for login in $logins; do
	case "$login" in
		*[!a-z0-9_-]*)
			permission=none
			;;
		*)
			check_deadline_or_exit "$observed_head"
			if gh api "repos/$repository/collaborators/$login/permission" >"$permission_file" 2>"$permission_error_file"; then
				permission=$(jq -er '.permission | select(type == "string" and length > 0) | ascii_downcase' "$permission_file" 2>/dev/null) || author_unavailable
			elif grep -q 'HTTP 404' "$permission_error_file" 2>/dev/null; then
				permission=none
			else
				author_unavailable
			fi
			;;
	esac
	permissions_json=$(printf '%s' "$permissions_json" | jq -c --arg login "$login" --arg permission "$permission" '. + {($login): $permission}') || author_unavailable
done

classification_json=$(classify classify) || classification_failed

response_counts=$(printf '%s' "$classification_json" | jq -c '.response_counts')
has_response=$(printf '%s' "$classification_json" | jq -r 'if .request_state == "superseded" or (.response_counts.top_level + .response_counts.formal_reviews + .response_counts.inline_comments) > 0 then "responded" else "pending" end')
jq -cn \
	--arg state "$has_response" \
	--arg observed_head_sha "$observed_head" \
	--arg reason "$has_response" \
	--slurpfile view "$view_file" \
	--argjson reviews "$reviews_json" \
	--argjson inline "$inline_json" \
	--argjson counts "$response_counts" \
	--argjson classification "$classification_json" \
	--argjson late_approval_only "$late_approval_only" \
	'{state:$state,observed_head_sha:$observed_head_sha,reason:(if $late_approval_only then "late-approval-recheck" else $reason end),late_approval_only:$late_approval_only,snapshot:{pull_request_view:$view[0],formal_reviews:$reviews,inline_comments:$inline,response_counts:$counts,classification:$classification}}'
