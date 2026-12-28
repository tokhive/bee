package bee

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"time"

	"github.com/tokhive/bee/beewire"
)

// Hive only knows that it holds no credential for an account, and says so with
// the reason it gives for a lost sign-in. Why the credential did not arrive is
// known here: when Bee read it but could not hand it over, the sign-in is fine
// and signing in again would change nothing. The codes below say what stopped
// it; each has its explanation.
const (
	submissionUntrustedTEE = "submission_untrusted_tee"
	submissionUnreachable  = "submission_unreachable"
	submissionRefused      = "submission_refused"
	submissionFailed       = "submission_failed"
)

// statusUnsubmitted is the status of an account or key whose credential Bee
// cannot hand to Hive. Only the running Bee can tell, so beewire's statuses,
// which Hive shares, do not have it.
const statusUnsubmitted = "unsubmitted"

// unreadSourceError marks a request that failed while the local sign-in could
// not be read either: the sign-in is then what stops the account, not the
// request.
type unreadSourceError struct{ cause error }

func (e *unreadSourceError) Error() string { return e.cause.Error() }
func (e *unreadSourceError) Unwrap() error { return e.cause }

// submissionProblemOf is why a synchronization that failed with err did not
// hand the credential over, or nil when it did not fail or never had one.
func submissionProblemOf(err error) *controlProblem {
	var unread *unreadSourceError
	if err == nil || errors.As(err, &unread) {
		return nil
	}
	code := submissionFailed
	var refused *apiFailure
	// A request to an official service can fail to connect too, so only one to
	// Hive says that Hive cannot be reached.
	var toHive *connectionRequestFailure
	var request *url.Error
	switch {
	case errors.Is(err, errUntrustedTEE):
		code = submissionUntrustedTEE
	case errors.As(err, &refused):
		code = submissionRefused
	case errors.As(err, &toHive) && (errors.As(toHive.cause, &request) || errors.Is(toHive.cause, context.DeadlineExceeded)):
		code = submissionUnreachable
	}
	return &controlProblem{Code: code, Message: connectionMessage(err, "")}
}

// beginSubmission marks source as not having finished a synchronization on
// this connection, until setSubmission says how it went.
func (s *runStatus) beginSubmission(source string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.submitting == nil {
		s.submitting = map[string]bool{}
	}
	s.submitting[source] = true
}

// setSubmission records why source's credential could not be handed to Hive,
// nil once it was, and tells the desktop app with event when that changes.
func (s *runStatus) setSubmission(source string, problem *controlProblem, event controlEvent) {
	if s == nil {
		return
	}
	s.mu.Lock()
	before, first := s.submissions[source], s.submitting[source]
	delete(s.submitting, source)
	if problem == nil {
		delete(s.submissions, source)
	} else {
		if s.submissions == nil {
			s.submissions = map[string]*controlProblem{}
		}
		s.submissions[source] = problem
	}
	s.mu.Unlock()
	if first || (before == nil) != (problem == nil) || before != nil && before.Code != problem.Code {
		s.publish(event)
	}
}

// submission is what last kept source's credential from Hive, if anything,
// and whether its first synchronization on this connection is still running.
func (s *runStatus) submission(source string) (problem *controlProblem, submitting bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.submissions[source], s.submitting[source]
}

// submissionKey names an official API key among the submissions by its file,
// since several keys share one source.
func submissionKey(file string) string { return "key:" + file }

// explainSubmission replaces the status Hive's reasons lead to when all they
// say is that Hive has no credential and this Bee knows why: problem kept it
// from handing the credential over, or it is submitting it for the first time
// since it connected. Anything else Hive says, such as a pause or a rejected
// sign-in, stands.
func (p *controlPlatform) explainSubmission(platform string, problem *controlProblem, submitting bool) {
	missing := []string{beewire.AccountReason(platform, "source_unavailable"), beewire.ReasonAccountNotRegistered, beewire.ReasonAuthorizationUnavailable}
	if !slices.Contains(missing, p.Status.Reason) {
		return
	}
	if problem != nil {
		why := explainCode(problem.Code)
		p.Status = beewire.SupplyStatus{ID: statusUnsubmitted, Label: "Unsubmitted", Severity: beewire.SeverityWarning,
			Summary: why.Cause.En, Steps: []string{why.Fix.En}, Reason: problem.Code}
		p.SubmissionProblem = problem
	} else if submitting {
		p.Status = beewire.SupplyStatusOf(beewire.PlatformSupply{Platform: platform, Reasons: []string{beewire.ReasonAuthorizationUnavailable}}, nil, time.Now())
	}
}
