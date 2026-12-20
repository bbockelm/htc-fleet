package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/bbockelm/htc-fleet/api"
)

const (
	gatherActivity = 2 * time.Second
	// activityLimit is how long one batch of activity may hold up the audit
	// trail and the logs.
	activityLimit = 15 * time.Second
	// The service takes nothing from its future. A record from no more than
	// farAhead of now waits until it is past, or the clock is right; one from
	// later is given up.
	slightlyAhead = 4 * time.Minute
	farAhead      = time.Hour
	// errInvalidRequest is the service's answer to a batch that it will never
	// take.
	errInvalidRequest = "invalid_request"
)

var (
	// errAgain means that the next attempt is worth making at once.
	errAgain = errors.New("not yet")
	// errAhead means that the lane's hold is set already.
	errAhead = errors.New("the machine's clock is ahead of the service's")
)

func (s *sender) someActivity() bool {
	if s.activity == nil {
		return false
	}
	_, n := s.activity.waiting()
	return n > 0
}

// sendActivity sends one batch of what the machine did.
func (s *sender) sendActivity(ctx context.Context) (bool, error) {
	lines, more, err := s.activity.batch(activitySource, s.acts.limit, s.secrets)
	if err != nil || lines == nil {
		return false, errors.Join(err, errLocal)
	}
	b, err := s.activityBatch(lines)
	if err != nil {
		return false, err
	}
	if err := s.fleet.signIn(ctx); err != nil {
		return false, err // what follows tells the batch's own refusal from this
	}
	next, err := s.postActivity(ctx, b)
	if code := errorCode(err); code == errInvalidRequest || tooLarge(err) {
		// One record spoils the rest. Halves find it.
		if n := len(b.Records); n > 1 {
			s.most = n / 2
			return false, errAgain
		}
		// It is never taken, and those after it need not wait. The next is
		// tried alone too, since refused ones often come in a row.
		s.most = 1
		s.activityFailed(err) // once, until a batch goes through
		if err := s.giveUp(lines, "the service refused them"); err != nil {
			return false, err
		}
		return false, errAgain
	}
	if err != nil {
		return false, err
	}
	if s.most > 0 {
		// The batches grow back as they are taken.
		if s.most *= 2; s.most >= api.MaxActivityRecords {
			s.most = 0
		}
	}
	progress, err := s.activity.acknowledge(lines, next)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errLocal, err)
	}
	if !progress {
		return false, errStuck
	}
	if more = more || next < b.First+int64(len(lines.Lines)); !more {
		s.most = 0
	}
	return more, nil
}

// activityBatch makes a batch of the first lines that may be sent now.
func (s *sender) activityBatch(lines *api.LogBatch) (*api.ActivityBatch, error) {
	most := api.MaxActivityRecords
	if s.most > 0 {
		most = s.most
	}
	b := &api.ActivityBatch{StreamID: lines.StreamID, First: lines.First}
	latest := time.Now().Add(s.fleet.clockError() + slightlyAhead)
	for _, l := range lines.Lines[:min(len(lines.Lines), most)] {
		var r api.ActivityRecord
		err := json.Unmarshal([]byte(l.Text), &r)
		ahead := time.Duration(0)
		switch {
		case err != nil:
		case r.Interval != nil:
			ahead = r.Interval.End.Sub(latest)
		case r.Hour != nil:
			ahead = r.Hour.Start.Sub(latest)
		}
		if err == nil && ahead <= 0 {
			b.Records = append(b.Records, r)
			continue
		}
		if len(b.Records) > 0 {
			break
		}
		if err == nil && ahead <= farAhead {
			s.acts.hold = time.Now().Add(min(ahead, 10*time.Minute) + time.Second)
			return nil, errAhead
		}
		why := "they are from the future"
		if err != nil {
			why = "they cannot be read"
		}
		if err := s.giveUp(lines, why); err != nil {
			return nil, err
		}
		return nil, errAgain
	}
	return b, nil
}

// giveUp passes over the first record of a batch, which will never be taken.
func (s *sender) giveUp(b *api.LogBatch, why string) error {
	s.activityLost(why, 1)
	if _, err := s.activity.acknowledge(b, b.First+1); err != nil {
		return fmt.Errorf("%w: %w", errLocal, err)
	}
	return nil
}

// postActivity sends a batch, unless the program ends meanwhile: then what is
// left of the audit trail goes first.
func (s *sender) postActivity(ctx context.Context, b *api.ActivityBatch) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, activityLimit)
	defer cancel()
	interrupted := make(chan struct{})
	select {
	case <-s.ending:
	default:
		go func() {
			select {
			case <-s.ending:
				close(interrupted)
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	next, err := s.post(ctx, api.ActivityPath, b)
	select {
	case <-interrupted:
		if err != nil {
			return 0, errAgain
		}
	default:
	}
	return next, err
}

// activityFailed logs why activity does not go out, once for each reason. It is
// no problem of the owner's, nor one that the service need hear of: where the
// service cannot be reached at all, the other lanes say so.
func (s *sender) activityFailed(err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	var e *apiError
	if errors.As(err, &e) && e.status == http.StatusNotFound {
		text = "the service does not take it yet"
	}
	if text != "" && text != s.actsProblem {
		s.log.Info("what the machine did is kept for later", "why", text)
	}
	s.actsProblem = text
}
