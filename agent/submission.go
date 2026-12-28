package bee

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/tokhive/bee/beewire"
)

// Hive only knows that it holds no credential for an account, and says so with
// the reason it gives for a lost sign-in. Why the credential did not arrive is
// known here: when Bee read it but could not hand it over, signing in again
// would change nothing. The codes below say what stopped
// it; each has its explanation.
const (
	submissionUntrustedTEE = "submission_untrusted_tee"
	submissionUnreachable  = "submission_unreachable"
	// submissionHiveError is any error Hive answered with on the way, also to
	// what Bee asks before it registers the credential: not a refusal of it.
	submissionHiveError = "submission_hive_error"
	submissionFailed    = "submission_failed"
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

// submittedError marks a failure met after Hive took the credential, such as
// one of the capability report that follows it.
type submittedError struct{ cause error }

func (e *submittedError) Error() string { return e.cause.Error() }
func (e *submittedError) Unwrap() error { return e.cause }

// submissionProblemOf is why a synchronization that failed with err did not
// hand the credential over, or nil when it did not fail, never had one or failed
// only after Hive took it.
func submissionProblemOf(err error) *controlProblem {
	var unread *unreadSourceError
	var submitted *submittedError
	if err == nil || errors.As(err, &unread) || errors.As(err, &submitted) {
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
		code = submissionHiveError
	case errors.As(err, &toHive) && (errors.As(toHive.cause, &request) || errors.Is(toHive.cause, context.DeadlineExceeded)):
		code = submissionUnreachable
	}
	return &controlProblem{Code: code, Message: connectionMessage(err, "")}
}

// signInChanged reports whether a synchronization gave up because the local
// sign-in was replaced while it ran: it says nothing of the new one.
func signInChanged(err error) bool {
	return errors.Is(err, errSourceChanged) || errors.Is(err, errClaudeSourceChanged) || errors.Is(err, errAntigravitySourceChanged)
}

// usableSignInError is a failure met with a sign-in that was read and that
// nobody turned down, such as an official service that does not answer or a
// lock Bee cannot take: signing in again would not mend it.
type usableSignInError struct{ cause error }

func (e *usableSignInError) Error() string { return e.cause.Error() }
func (e *usableSignInError) Unwrap() error { return e.cause }

// signInUsable marks err as one met with a usable sign-in, unless it is that
// the sign-in was replaced.
func signInUsable(err error) error {
	if err == nil || signInChanged(err) {
		return err
	}
	return &usableSignInError{err}
}

// sourceStoppedError is a synchronization that ended as it should with Hive
// told that it cannot use the sign-in for now, though it is not lost: it was
// replaced, or something else is in the way.
type sourceStoppedError struct{ cause error }

func (e *sourceStoppedError) Error() string { return e.cause.Error() }
func (e *sourceStoppedError) Unwrap() error { return e.cause }

// signInLost reports whether reason, for which a source is stopped, is the
// sign-in itself: missing, unreadable, expired or turned down.
func signInLost(reason error) bool {
	var usable *usableSignInError
	return !signInChanged(reason) && !errors.As(reason, &usable)
}

// sourceStopped is how a synchronization ends once Hive was told that the
// sign-in is unavailable for reason. Hive's own word for that, a lost sign-in,
// is right unless this says otherwise.
func sourceStopped(reason error) error {
	if signInLost(reason) {
		return nil
	}
	return &sourceStoppedError{reason}
}

// sourceStopFailed is how it ends when err kept Hive from being told.
func sourceStopFailed(reason, err error) error {
	if signInLost(reason) {
		return &unreadSourceError{err}
	}
	return fmt.Errorf("%w: %w", reason, err)
}

// submissionFailure is a problem that kept a credential from Hive, and the
// fingerprint of the API key it was met with.
type submissionFailure struct {
	problem *controlProblem
	print   string
}

// beginSubmission marks source as not having finished a synchronization on
// this connection, until setSubmission says how it went. What the last
// connection met stays until then.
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

// restartSubmission marks source's sign-in as replaced and not submitted yet,
// until setSubmission says how that went: what kept the old one from Hive says
// nothing of it. It tells the desktop app with event when that changes what
// was recorded.
func (s *runStatus) restartSubmission(source string, event controlEvent) {
	if s == nil {
		return
	}
	s.mu.Lock()
	_, failed := s.submissions[source]
	changed := failed || !s.submitting[source]
	delete(s.submissions, source)
	if s.submitting == nil {
		s.submitting = map[string]bool{}
	}
	s.submitting[source] = true
	s.mu.Unlock()
	if changed {
		s.publish(event)
	}
}

// setSubmission records why source's credential could not be handed to Hive,
// nil once it was, and tells the desktop app with event when that changes.
//
// print is the fingerprint of the API key the attempt read, empty for an
// account: a file whose key is replaced must not pass the old key's problem on
// to the new one.
func (s *runStatus) setSubmission(source, print string, problem *controlProblem, event controlEvent) {
	if s == nil {
		return
	}
	s.mu.Lock()
	before, first := s.submissions[source], s.submitting[source]
	changed := (before.problem == nil) != (problem == nil) || problem != nil && (before.print != print || before.problem.Code != problem.Code)
	delete(s.submitting, source)
	if problem == nil {
		delete(s.submissions, source)
	} else {
		if s.submissions == nil {
			s.submissions = map[string]submissionFailure{}
		}
		s.submissions[source] = submissionFailure{problem, print}
	}
	s.mu.Unlock()
	if first || changed {
		s.publish(event)
	}
}

// submission is what last kept source's credential, for an API key the one
// with fingerprint print, from Hive, if anything, and whether its first
// synchronization on this connection, or of a replaced sign-in, is still to finish.
func (s *runStatus) submission(source, print string) (problem *controlProblem, submitting bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if failure := s.submissions[source]; failure.print == print {
		problem = failure.problem
	}
	return problem, s.submitting[source]
}

// watchSubmission is submission for a reading of Hive that begins now: call
// the returned function once Hive has answered. A submission that finished
// meanwhile leaves no trace here, while the answer may be from before Hive had
// the credential, so what held at the beginning then still explains it; the
// event setSubmission published has the app read again.
func (s *runStatus) watchSubmission(source, print string) func() (problem *controlProblem, submitting bool) {
	before, wasSubmitting := s.submission(source, print)
	return func() (*controlProblem, bool) {
		if problem, submitting := s.submission(source, print); problem != nil || submitting {
			return problem, submitting
		}
		return before, wasSubmitting
	}
}

// submissionKey names an official API key among the submissions by its kind
// and file: several keys share one source, and two kinds may name one file.
func submissionKey(kind, file string) string { return "key:" + kind + ":" + file }

// explainSubmission replaces the status Hive's reasons lead to when all they
// say is that Hive has no credential and this Bee knows why: problem kept it
// from handing the credential over, or it is submitting it for the first time
// since it connected. Anything else Hive says that submitting would not clear,
// such as a pause or a rejected sign-in, stands, also beside a missing
// credential, which SupplyStatusOf puts before a pause.
func (p *controlPlatform) explainSubmission(platform string, problem *controlProblem, submitting bool) {
	missing := []string{beewire.AccountReason(platform, "source_unavailable"), beewire.ReasonAccountNotRegistered, beewire.ReasonAuthorizationUnavailable}
	if !slices.Contains(missing, p.Status.Reason) || problem == nil && !submitting {
		return
	}
	rest := p.Supply
	rest.Reasons = slices.DeleteFunc(slices.Clone(rest.Reasons), func(reason string) bool { return slices.Contains(missing, reason) })
	switch behind := beewire.SupplyStatusOf(rest, p.Capabilities.Windows, time.Now()); behind.ID {
	case "ready", "syncing", "exhausted", "throttled", "busy", "blocked":
		// Follows from the missing credential, clears by itself, or is not
		// known to this Bee.
	default:
		p.Status = behind
		return
	}
	if problem != nil {
		why := explainCode(problem.Code)
		p.Status = beewire.SupplyStatus{ID: statusUnsubmitted, Label: "Unsubmitted", Severity: beewire.SeverityWarning,
			Summary: why.Cause.En, Steps: []string{why.Fix.En}, Reason: problem.Code}
		p.SubmissionProblem = problem
	} else {
		p.Status = beewire.SupplyStatusOf(beewire.PlatformSupply{Platform: platform, Reasons: []string{beewire.ReasonAuthorizationUnavailable}}, nil, time.Now())
	}
}
