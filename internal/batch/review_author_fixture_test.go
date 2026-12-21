package batch

import "github.com/rafaelromao/sandman/internal/github"

// fixtureReviewer is the GitHub login the review fixtures give every comment,
// formal review and inline comment that names no author. GitHub names the
// author of every response, review evidence counts only from an author with
// write access, and the fake clients grant write access to every login a test
// does not restrict.
const fixtureReviewer = "reviewer"

func attributedComments(comments []github.PRComment) []github.PRComment {
	if comments == nil {
		return nil
	}
	attributed := make([]github.PRComment, len(comments))
	for i, comment := range comments {
		if comment.AuthorLogin == "" {
			comment.AuthorLogin = fixtureReviewer
		}
		attributed[i] = comment
	}
	return attributed
}

func attributedReviews(reviews []github.PRReview) []github.PRReview {
	if reviews == nil {
		return nil
	}
	attributed := make([]github.PRReview, len(reviews))
	for i, review := range reviews {
		if review.AuthorLogin == "" {
			review.AuthorLogin = fixtureReviewer
		}
		attributed[i] = review
	}
	return attributed
}

func attributedReviewComments(comments []github.PRReviewComment) []github.PRReviewComment {
	if comments == nil {
		return nil
	}
	attributed := make([]github.PRReviewComment, len(comments))
	for i, comment := range comments {
		if comment.AuthorLogin == "" {
			comment.AuthorLogin = fixtureReviewer
		}
		attributed[i] = comment
	}
	return attributed
}
