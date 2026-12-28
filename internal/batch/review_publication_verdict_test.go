package batch

import (
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/reviewpub"
)

// A daemon CHANGES_REQUESTED verdict is repair evidence even when its prose
// carries no mechanical code anchor.
func TestReviewPublicationVerdict_DaemonChangesRequestedIsFeedback(t *testing.T) {
	body := "## Summary\nThe retry loop loses the request.\n\n## Suggested next steps\nKeep the request across retries.\n\n## Decision\n**CHANGES_REQUESTED**\n\n" +
		reviewpub.Marker(reviewpub.ChangesRequested) + "\n" + reviewpub.Identity("request", "current-sha")
	s, _, pr, workDir, _ := informalApprovalLifecycleFixture(t, body)
	pr.StatusCheckRollup = "success"
	observedLifecycle17 := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
	status, extras, handled := observedLifecycle17.status(), observedLifecycle17.Evidence, observedLifecycle17.handled()
	if !handled || status != "resume" || extras["gate"] != string(gateActionableFeedback) {
		t.Fatalf("daemon changes requested = %s/%v, want actionable feedback", status, extras)
	}
}

// An unknown daemon verdict never becomes repair evidence: when unsure, the
// run keeps waiting on its request instead of relaunching the implementor.
func TestReviewPublicationVerdict_UnknownDaemonVerdictIsNeverFeedback(t *testing.T) {
	body := "## Summary\nSee `worker.go:12` for the retry loop.\n\n## Decision\nPending a second look at worker.go.\n\n" + reviewpub.Identity("request", "current-sha")
	s, _, pr, workDir, _ := informalApprovalLifecycleFixture(t, body)
	pr.StatusCheckRollup = "success"
	observedLifecycle29 := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
	status, extras, handled := observedLifecycle29.status(), observedLifecycle29.Evidence, observedLifecycle29.handled()
	if handled && status == "resume" && extras["gate"] == string(gateActionableFeedback) {
		t.Fatalf("unknown daemon verdict = %s/%v, must not relaunch for feedback", status, extras)
	}
}

// A publication bound to another head is not a response to this request: an
// approval of an older head cannot approve the current one.
func TestReviewPublicationVerdict_PublicationForAnotherHeadIsStale(t *testing.T) {
	body := "## Decision\n**APPROVED**\n\n" + reviewpub.Marker(reviewpub.Approved) + "\n" + reviewpub.Identity("request", "older-sha")
	s, client, pr, workDir, _ := informalApprovalLifecycleFixture(t, "placeholder")
	client.comments[1].Body = body
	pr.StatusCheckRollup = "success"
	observedLifecycle42 := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
	status, extras, handled := observedLifecycle42.status(), observedLifecycle42.Evidence, observedLifecycle42.handled()
	if !handled || status != "await" || extras["reason"] == "REVIEW_APPROVED" {
		t.Fatalf("approval of another head = %s/%v, want the current request to keep waiting", status, extras)
	}
}

// The daemon keys a trigger by its revision. The runtime recomputes that key
// from the live comment, so the daemon's review of an edited trigger matches.
func TestReviewPublicationVerdict_EditedTriggerRevisionMatches(t *testing.T) {
	s, client, pr, workDir, _ := informalApprovalLifecycleFixture(t, "placeholder")
	edited := client.comments[0].CreatedAt.Add(30 * time.Second).Truncate(time.Second)
	client.comments[0].UpdatedAt = edited
	client.comments[1].Body = "## Decision\n**APPROVED**\n\n" + reviewpub.Marker(reviewpub.Approved) + "\n" +
		reviewpub.Identity(reviewpub.TriggerKey("request", edited), "current-sha")
	pr.StatusCheckRollup = "success"
	observedLifecycle57 := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
	status, extras, handled := observedLifecycle57.status(), observedLifecycle57.Evidence, observedLifecycle57.handled()
	if !handled || status != "resume" || extras["reason"] != "REVIEW_APPROVED" {
		t.Fatalf("review of the edited trigger = %s/%v, want approval", status, extras)
	}
}

// Human and third-party approvals carry no publication identity and keep the
// prose rules, including the paraphrases the real daemon reports used.
func TestReviewPublicationVerdict_ProseApprovalsWithoutPublication(t *testing.T) {
	reports := capturedApprovingReports(t)
	for _, name := range []string{"approved-daemon-29-first.md", "approved-daemon-29-second.md", "approved-daemon-29-third.md", "approved-daemon-29-fourth.md", "approved-daemon-29-fifth.md", "approved-daemon-29-final.md", "approved-daemon-30.md"} {
		t.Run(name, func(t *testing.T) {
			prose := reviewpub.StripMarkers(reports[name])
			if !reviewDecisionApprovedBody(prose) {
				for _, section := range collectReviewApprovalSections(prose) {
					if !section.permitsApproval() {
						t.Errorf("rejected %s section: %s", section.kind, section.text)
					}
				}
				t.Fatal("paraphrased approving report rejected without its publication identity")
			}
		})
	}
	for _, human := range []string{"LGTM, approved.", "Looks good to me. Approved."} {
		if !reviewDecisionApprovedBody(human) {
			t.Fatalf("human approval %q rejected", human)
		}
	}
}

// Issue #2939: every real approving report is an approval in each form the
// runtime can meet it — published with the daemon's approved verdict, as the
// pre-verdict daemon published it, and as plain prose with no publication
// identity. Fixes that patch prose phrasing one report at a time keep
// regressing; this corpus is the regression net for all of them.
func TestReviewPublicationVerdict_ApprovingReportCorpus(t *testing.T) {
	reports := capturedApprovingReports(t)
	if _, ok := reports["approved-sandman-tests-33.md"]; !ok {
		t.Fatal("corpus lacks the #2939 report (sandman-tests PR #33, comment 6514897469)")
	}
	for name, report := range reports {
		prose := reviewpub.StripMarkers(report)
		for form, body := range map[string]string{
			"published": reviewpub.Body(prose, "request", "current-sha"),
			"legacy":    prose + "\n\n" + reviewpub.Identity("request", "current-sha"),
			"prose":     prose,
		} {
			t.Run(name+"/"+form, func(t *testing.T) {
				if !reviewDecisionApprovedBody(body) {
					for _, section := range collectReviewApprovalSections(prose) {
						if !section.permitsApproval() {
							t.Errorf("rejected %s section: %s", section.kind, section.text)
						}
					}
					t.Fatal("real approving report rejected")
				}
			})
		}
		if publishedApprovalContradicted(reviewpub.Body(prose, "request", "current-sha")) {
			t.Errorf("%s: published approval reads as contradicted", name)
		}
	}
}

// Issue #2939: only the verdict sections (Findings, Suggested next steps and
// Decision) may contradict a published daemon approval. Descriptive sections
// describe the change under review and never veto it, whatever their prose.
func TestReviewPublicationVerdict_DescriptiveSectionsNeverVetoPublishedApproval(t *testing.T) {
	verdict := "\n\n## Findings\nNone.\n\n## Suggested next steps\nNo author changes requested.\n\n## Decision\n**APPROVED**\n"
	for _, tc := range []struct{ name, section string }{
		{"summary code behaviour", "## Summary\n`scheduled.ts` writes `shard:{i}` only if every fetch succeeds, then merges all shards."},
		{"summary verified fix", "## Summary\nThe new commit keeps image URLs only if they are http(s)."},
		{"summary unmet history", "## Summary\nThe timeout criterion was unmet in the previous head; this head meets it."},
		{"spec severity count", "## Spec\n1 finding; worst: Important. The timeout criterion is unmet."},
		{"standards conditional", "## Standards\nThe helper retries only after a transient failure."},
		{"quality metrics", "## Quality check\n### Metrics\n- Cognitive complexity: ~8. Must stay under 15.\n\n### Tools used\nManual review."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			published := reviewpub.Body(tc.section+verdict, "request", "current-sha")
			if publishedApprovalContradicted(published) || !reviewDecisionApprovedBody(published) {
				t.Fatal("descriptive section vetoed the daemon's published approval")
			}
		})
	}
}

// Issue #2939: the prose fallback for bodies without a verdict does not read a
// condition describing code behaviour as a conditional approval. A condition
// that governs the approval or the merge still contradicts it.
func TestReviewPublicationVerdict_ProseConditionsGoverningApproval(t *testing.T) {
	report := func(summary string) string {
		return "## Summary\n" + summary + "\n\n## Findings\nNone.\n\n## Suggested next steps\nNone.\n\n## Decision\n**APPROVED**\n"
	}
	if !reviewDecisionApprovedBody(report("The worker writes the shard only if every fetch succeeds, then merges all shards.")) {
		t.Fatal("a description of code behaviour read as a conditional approval")
	}
	// Issue #2995: a condition only contradicts approval when it directly
	// governs the merge/approval word. Describing already-merged work does not.
	for _, summary := range []string{
		"Issues merged into main are closed when GitHub sees the closing keyword.",
		"The approval flow now waits until CI is green.",
	} {
		if !reviewDecisionApprovedBody(report(summary)) {
			t.Fatalf("description of already-merged work %q read as a conditional approval", summary)
		}
	}
	for _, summary := range []string{
		"Merge only after the race in worker.go is fixed.",
		"Only if the race is fixed should this be merged.",
		"Approve only once the timeout test passes.",
		"LGTM only if the timeout test passes.",
		"Approval only after the race is fixed.",
		"Can be merged once the race in worker.go is fixed.",
		"Merge when the race in worker.go is fixed.",
		"Merge this PR after the race in worker.go is fixed.",
		"Approve once the timeout criterion is met.",
		"Approved if the flaky test is quarantined.",
		"LGTM, merge after the migration lands.",
		"Merge only after the race is fixed.",
		"Safe to merge if CI is green and the race is fixed.",
		"Merge only; after fixing the race in worker.go.",
	} {
		if reviewDecisionApprovedBody(report(summary)) {
			t.Fatalf("conditional approval %q accepted", summary)
		}
	}
	// A published approval whose next steps make it conditional is unsure.
	published := reviewpub.Body("## Findings\nNone.\n\n## Suggested next steps\nLGTM only if the timeout test passes.\n\n## Decision\n**APPROVED**\n", "request", "current-sha")
	if reviewDecisionApprovedBody(published) {
		t.Fatal("published approval with a conditional LGTM accepted")
	}
}

func TestReviewPublicationVerdict_MergeConditionsInSuggestedNextSteps(t *testing.T) {
	for _, tc := range []struct{ name, steps string }{
		{"current PR", "No author changes requested. Merge the current PR after the race in worker.go is fixed."},
		{"numbered PR", "None. Merge PR #3002 once the race in worker.go is fixed."},
		{"numbered pull request", "None. Merge this pull request #3002 once the race in worker.go is fixed."},
		{"bare PR number", "None. Merge #3002 once the race in worker.go is fixed."},
		{"semicolon", "None. Merge only; after fixing the race in worker.go."},
		{"semicolon without no-change opener", "Merge only; after fixing the race in worker.go."},
		{"semicolon after merge command", "None. Merge; after the race in worker.go is fixed."},
		{"merge target", "None. Can be merged into main once the race in worker.go is fixed."},
		{"merge to target", "None. Merge to main after the race in worker.go is fixed."},
		{"generic object", "None. Merge the branch after the race in worker.go is fixed."},
		{"but only", "None. Merge, but only after the race in worker.go is fixed."},
		// A configured, non-generic merge target is still part of the merge
		// phrase it governs.
		{"configured merge target", "None. Can be merged into `release/next` once the race in worker.go is fixed."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prose := "## Suggested next steps\n" + tc.steps + "\n\n## Decision\n**APPROVED**\n"
			published := reviewpub.Body(prose, "request", "current-sha")
			if !publishedApprovalContradicted(published) {
				t.Error("condition did not contradict the published verdict")
			}
			for form, body := range map[string]string{
				"published": published,
				"legacy":    prose + "\n" + reviewpub.Identity("request", "current-sha"),
				"prose":     prose,
			} {
				if reviewDecisionApprovedBody(body) {
					t.Errorf("%s: conditional report accepted as approval", form)
				}
			}
		})
	}
}

// A merge word ending one Summary paragraph and a conjunction opening the
// next paragraph are two separate statements, not one governing condition.
// reviewJoinSoftLines deliberately preserves the paragraph break; the
// condition-spacing regex must not cross it.
func TestReviewPublicationVerdict_SummaryParagraphBoundaryDoesNotGovern(t *testing.T) {
	prose := "## Summary\nThe earlier PR was already merged\n\nWhen an issue is closed, its dependents become eligible.\n\n" +
		"## Findings\nNone.\n\n## Suggested next steps\nNone.\n\n## Decision\n**APPROVED**\n"
	published := reviewpub.Body(prose, "request", "current-sha")
	if publishedApprovalContradicted(published) {
		t.Fatal("paragraph-separated merge/conjunction read as a governing condition")
	}
	for form, body := range map[string]string{
		"published": published,
		"legacy":    prose + "\n" + reviewpub.Identity("request", "current-sha"),
		"prose":     prose,
	} {
		if !reviewDecisionApprovedBody(body) {
			t.Errorf("%s: paragraph-separated description rejected", form)
		}
	}
}

func TestReviewPublicationVerdict_StandaloneAndNestedHeadings(t *testing.T) {
	// Only the documented descriptive sections hide nested headings; any other
	// title, including one that does not start with "Review", keeps them governing.
	for _, wrapper := range []string{
		"", "# Review\n\n", "## Review\n\n", "## Code review: PR #3002 ##\n\n",
		"## Automated code review\n\n", "## Sandman review\n\n", "## PR #3002 review\n\n", "## Review summary\n\n", "## Test results\n\n",
	} {
		t.Run("governing under "+wrapper, func(t *testing.T) {
			report := wrapper + "### Suggested next steps\nFix the race in worker.go before merging.\n\n## Decision\n**APPROVED**\n"
			published := reviewpub.Body(report, "request", "current-sha")
			legacy := report + "\n" + reviewpub.Identity("request", "current-sha")
			if !publishedApprovalContradicted(published) || reviewDecisionApprovedBody(published) || reviewDecisionApprovedBody(legacy) {
				t.Error("governing next steps did not veto the approving report")
			}
			if !reviewDecisionApprovedBody(wrapper + "### Decision\n**LGTM**\n") {
				t.Error("governing prose decision rejected")
			}
		})
	}
	for _, heading := range []string{"Quality check", "Quality check: local metrics", "Quality check ##", "Summary", "Standards", "Spec"} {
		t.Run(heading, func(t *testing.T) {
			report := "## " + heading + "\n### Metrics\n#### Findings\nImportant: complexity above the advisory threshold.\n\n" +
				"### Suggested next steps\nFix the race in a separate effort.\n\n## Decision\n**APPROVED**\n"
			published := report + "\n" + reviewpub.Marker(reviewpub.Approved) + "\n" + reviewpub.Identity("request", "current-sha")
			if publishedApprovalContradicted(published) || !reviewDecisionApprovedBody(published) {
				t.Fatal("nested quality notes vetoed the published approval")
			}
		})
	}
}

func TestReviewPublicationVerdict_DescribedMergeInSuggestedNextSteps(t *testing.T) {
	for _, description := range []string{
		"The existing workflow merges the current PR; when it does, GitHub closes the linked issue.",
		"The earlier PR was already merged; when GitHub sees the closing keyword, it closes the issue.",
		"The existing workflow merges the current PR when the simulator emits its completion event.",
		"Issues merged into main are closed when GitHub sees the closing keyword.",
	} {
		prose := "## Suggested next steps\nNone. " + description + "\n\n## Decision\n**APPROVED**\n"
		published := reviewpub.Body(prose, "request", "current-sha")
		if publishedApprovalContradicted(published) {
			t.Errorf("description %q contradicted the published verdict", description)
		}
		for form, body := range map[string]string{
			"published": published,
			"legacy":    prose + "\n" + reviewpub.Identity("request", "current-sha"),
			"prose":     prose,
		} {
			if !reviewDecisionApprovedBody(body) {
				t.Errorf("%s: description %q rejected", form, description)
			}
		}
	}
}

// Wording variants of the no-change declaration and remarks addressed to the
// runtime are approvals; genuine contradictions still are not.
func TestReviewPublicationVerdict_ProseVariantsAndContradictions(t *testing.T) {
	report := func(summary, steps string) string {
		return "## Summary\n" + summary + "\n\n## Findings\nNone.\n\n## Suggested next steps\n" + steps + "\n\n## Decision\n**APPROVED**\n"
	}
	for _, tc := range []struct{ name, body string }{
		{"no code changes", report("Reviewed head abc.", "No code changes requested.")},
		{"no author code changes", report("Reviewed head abc.", "No author code changes requested.")},
		{"no implementation changes", report("Reviewed head abc.", "No implementation changes requested.")},
		{"runtime CI remark", report("Reviewed head abc.", "No code changes requested. The surrounding workflow should verify required remote CI before merging.")},
		{"runtime publication remark", report("Reviewed head abc.", "No author code changes requested. The surrounding runtime must handle the formal-review publication gap and verify remote CI. No authorized formal-review publication integration is available to this reviewer.")},
		{"workflow formal review remark", report("Reviewed head abc.", "No author changes requested. The surrounding workflow should publish a formal APPROVED review and verify remote CI before merging.")},
		{"negated summary", report("Approval is retained; no code changes requested.", "None.")},
		{"negated implementation summary", report("No implementation changes requested.", "None.")},
		// Issue #2995 (PR #2985, comment 7005406716): Suggested next steps that
		// only describe already-merged work do not contradict the approval.
		{"described merge until closed by hand", report("Reviewed head abc.", "None needed for this PR. As the PR body says, dependents of issues merged into a non-default base finish `blocked` again until those issues are closed by hand.")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !reviewDecisionApprovedBody(tc.body) {
				for _, section := range collectReviewApprovalSections(tc.body) {
					if !section.permitsApproval() {
						t.Errorf("rejected %s section: %s", section.kind, section.text)
					}
				}
				t.Fatal("approving variant rejected")
			}
		})
	}
	for _, tc := range []struct{ name, body string }{
		{"not approved", report("This is not approved yet.", "None.")},
		{"changes requested", report("Changes requested for the retry loop.", "None.")},
		{"explicit state", report("Verdict CHANGES_REQUESTED.", "None.")},
		{"conditional", report("Reviewed head abc.", "Approved once worker.go is fixed.")},
		{"author directive", report("Reviewed head abc.", "No code changes requested. Author should fix worker.go before merging.")},
		{"severity", "## Findings\n- Important: worker.go races.\n\n## Decision\n**APPROVED**\n"},
		{"blocking severity", "## Findings\n- Blocking: worker.go drops the request.\n\n## Decision\n**APPROVED**\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if reviewDecisionApprovedBody(tc.body) {
				t.Fatal("contradiction accepted as approval")
			}
		})
	}
}

// contradictedDaemonDecisions are daemon decisions that carry the closed-set
// APPROVED token while their own verdict sections contradict it (#2998).
var contradictedDaemonDecisions = []struct{ name, decision string }{
	{"runtime merge prohibition", "## Suggested next steps\nThe surrounding workflow must not merge until the race in worker.go:12 is fixed.\n\n## Decision\n**APPROVED**\n"},
	{"direct imperative", "## Suggested next steps\nFix the race in `worker.go:12`.\n\n## Decision\n**APPROVED**\n"},
	{"decision condition", "## Decision\n**APPROVED**\nOnly after the race is fixed.\n"},
	{"merge only after, no code anchor", "## Suggested next steps\nMerge only after the race is fixed.\n\n## Decision\n**APPROVED**\n"},
	{"unmet criterion finding", "## Findings\nThe timeout criterion is unmet.\n\n## Decision\n**APPROVED**\n"},
	{"author directive", "## Summary\nReviewed head abc.\n\n## Suggested next steps\nAuthor should fix worker.go before merging.\n\n## Decision\n**APPROVED**\n"},
	{"not approved yet in next steps", "## Summary\nReviewed head abc.\n\n## Suggested next steps\nThis is not approved yet.\n\n## Decision\n**APPROVED**\n"},
	{"changes requested finding", "## Findings\nChanges requested for the retry loop.\n\n## Decision\n**APPROVED**\n"},
	{"opposing verdict state in summary", "## Summary\nVerdict: CHANGES_REQUESTED.\n\n## Decision\n**APPROVED**\n"},
}

// A daemon approval whose author-facing prose contradicts it is not an
// approval, even though the daemon stamped its APPROVED verdict (#2998). The
// runtime logs an approval override and treats the report as requested
// changes: the implementor is relaunched with the report as feedback, also
// while CI is pending, exactly as for informal feedback.
func TestReviewPublicationVerdict_ContradictedDaemonApprovalIsRequestedChanges(t *testing.T) {
	for _, tc := range contradictedDaemonDecisions {
		marked := reviewpub.Body(tc.decision, "request", "current-sha")
		legacy := strings.TrimRight(reviewpub.StripMarkers(marked), "\n") + "\n\n" + reviewpub.Identity("request", "current-sha")
		for form, published := range map[string]string{"marked": marked, "legacy": legacy} {
			for _, checks := range []string{"pending", "success"} {
				t.Run(tc.name+"/"+form+"/CI "+checks, func(t *testing.T) {
					if verdict, ok := reviewpub.PublishedVerdict(published); !ok || verdict != reviewpub.Approved {
						t.Fatalf("published verdict = %q/%t, want a daemon APPROVED verdict", verdict, ok)
					}
					if reviewDecisionApprovedBody(published) {
						t.Fatal("contradicted daemon approval was accepted")
					}
					s, client, pr, workDir, _ := informalApprovalLifecycleFixture(t, "placeholder")
					client.comments[1].Body = published
					pr.StatusCheckRollup = checks
					observed := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
					status, extras, handled := observed.status(), observed.Evidence, observed.handled()
					if !handled || status != "resume" || extras["gate"] != string(gateActionableFeedback) || extras["reason"] != string(informalFeedbackReason) {
						t.Fatalf("contradicted daemon approval = %s/%v, want a feedback relaunch", status, extras)
					}
					request, _ := extras["review_request"].(map[string]any)
					if request[approvalOverrideKey] != approvalOverrideStatement {
						t.Fatalf("review_request = %v, want %s", request, approvalOverrideKey)
					}
					if feedback, _ := request["informal_feedback"].([]informalFeedbackEvidence); len(feedback) != 1 || feedback[0].Body != strings.TrimSpace(published) {
						t.Fatalf("informal_feedback = %v, want the contradicted report", request["informal_feedback"])
					}
				})
			}
		}
	}
	// Harmless runtime and publication remarks do not contradict it.
	for name, body := range capturedApprovingReports(t) {
		if publishedApprovalContradicted(body) {
			t.Errorf("captured approval %s reads as contradicted", name)
		}
	}
}

// An APPROVED decision beside a labelled Blocking or Important finding is an
// unknown daemon verdict: the daemon stamps no verdict, and an unknown verdict
// is never repair evidence, so the Run keeps waiting on its request.
func TestReviewPublicationVerdict_UnknownVerdictBesideSeverityFindingWaits(t *testing.T) {
	for _, tc := range []struct{ name, decision string }{
		{"nested important finding", "## Summary\nReviewed head abc.\n\n## Findings\n### Spec\n- Important: the timeout criterion is unmet in worker.go.\n\n## Decision\n**APPROVED**\n"},
		{"blocking finding", "## Findings\n- Blocking: `worker.go:12` drops the request on retry.\n\n## Decision\n**APPROVED**\n"},
	} {
		marked := reviewpub.Body(tc.decision, "request", "current-sha")
		legacy := strings.TrimRight(reviewpub.StripMarkers(marked), "\n") + "\n\n" + reviewpub.Identity("request", "current-sha")
		for form, published := range map[string]string{"marked": marked, "legacy": legacy} {
			t.Run(tc.name+"/"+form, func(t *testing.T) {
				if verdict, ok := reviewpub.PublishedVerdict(published); !ok || verdict != reviewpub.Unknown {
					t.Fatalf("published verdict = %q/%t, want an unknown daemon verdict", verdict, ok)
				}
				if reviewDecisionApprovedBody(published) || contradictedDaemonApproval(published) {
					t.Fatal("an unknown daemon verdict was approved or overridden")
				}
				s, client, pr, workDir, _ := informalApprovalLifecycleFixture(t, "placeholder")
				client.comments[1].Body = published
				pr.StatusCheckRollup = "success"
				observed := s.observeLifecycleForTest(t.Context(), workDir, gateTestBranch, "", "same-run")
				status, extras, handled := observed.status(), observed.Evidence, observed.handled()
				if handled && status == "resume" && (extras["reason"] == "REVIEW_APPROVED" || extras["gate"] == string(gateActionableFeedback)) {
					t.Fatalf("unknown daemon verdict = %s/%v, want neither merge work nor a feedback relaunch", status, extras)
				}
			})
		}
	}
}

// A daemon APPROVED report is exactly one of an approval and an approval
// override (#2998): its verdict sections either permit the approval or
// contradict it, so the runtime never both merges and relaunches on one report,
// and never judges the contradicted one by the prose rules. Anything that is
// not a daemon APPROVED (unknown verdicts, changes requested, prose bodies)
// is never an override.
func TestReviewPublicationVerdict_ApprovalAndOverrideAreExclusive(t *testing.T) {
	var bodies []string
	for _, report := range capturedApprovingReports(t) {
		prose := reviewpub.StripMarkers(report)
		bodies = append(bodies, reviewpub.Body(prose, "request", "current-sha"), prose+"\n\n"+reviewpub.Identity("request", "current-sha"), prose)
	}
	for _, tc := range contradictedDaemonDecisions {
		marked := reviewpub.Body(tc.decision, "request", "current-sha")
		bodies = append(bodies, marked, strings.TrimRight(reviewpub.StripMarkers(marked), "\n")+"\n\n"+reviewpub.Identity("request", "current-sha"), reviewpub.StripMarkers(marked))
	}
	for _, decision := range []string{
		"## Decision\n**CHANGES_REQUESTED**\n",
		"## Findings\n- Blocking: `worker.go:12` drops the request on retry.\n\n## Decision\n**APPROVED**\n",
		"## Suggested next steps\nNone needed for this PR. As the PR body says, dependents of issues merged into a non-default base finish `blocked` again until those issues are closed by hand.\n\n## Decision\n**APPROVED**\n",
		"## Summary\nWrites the shard only if every fetch succeeds.\n\n## Findings\nNone.\n\n## Suggested next steps\nNone.\n\n## Decision\n**APPROVED**\n",
	} {
		marked := reviewpub.Body(decision, "request", "current-sha")
		legacy := strings.TrimRight(reviewpub.StripMarkers(marked), "\n") + "\n\n" + reviewpub.Identity("request", "current-sha")
		bodies = append(bodies, marked, legacy, decision)
	}
	for _, body := range bodies {
		verdict, published := reviewpub.PublishedVerdict(body)
		approved, overridden := reviewDecisionApprovedBody(body), contradictedDaemonApproval(body)
		if published && verdict == reviewpub.Approved {
			if approved == overridden {
				t.Errorf("daemon APPROVED report: approved=%t override=%t, want exactly one:\n%s", approved, overridden, body)
			}
			if overridden != publishedApprovalContradicted(body) {
				t.Errorf("override = %t disagrees with the published contradiction:\n%s", overridden, body)
			}
			continue
		}
		if overridden {
			t.Errorf("a body that is not a daemon APPROVED was overridden (verdict %q, published %t):\n%s", verdict, published, body)
		}
	}
}
