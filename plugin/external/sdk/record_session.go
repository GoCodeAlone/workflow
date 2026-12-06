package sdk

import (
	"context"
	"errors"
	"sync"
)

var (
	errRecordSessionOpen      = errors.New("record session is not sealed")
	errRecordSessionSealed    = errors.New("record session is sealed")
	errRecordSessionOwner     = errors.New("record session owner is empty")
	errRecordSessionDuplicate = errors.New("record session owner already admitted")
	errRecordSessionRetired   = errors.New("record session owner is retired")
	errRecordSessionUnknown   = errors.New("record session owner is unknown")
	errRecordSessionFinished  = errors.New("record session producer already finished")
	errRecordSessionContext   = errors.New("record session join requires a context")
)

// recordSession is dormant producer bookkeeping, not an output-drain receipt.
// It has no SDK, transport, recorder, or process-global wiring. Owner IDs are
// opaque, unique for this session, and never reusable. Future integration must
// account for every producer, including provider-owned work outside live handles.
type recordSession struct {
	mu       sync.Mutex
	sealed   bool
	terminal bool
	failure  error
	pending  int
	owners   map[string]*recordSessionOwner
	changed  chan struct{}
}

type recordSessionOwner struct {
	retired  bool
	finished bool
}

type recordSessionProducer struct {
	session *recordSession
	owner   *recordSessionOwner
}

func newRecordSession() *recordSession {
	return &recordSession{
		owners:  make(map[string]*recordSessionOwner),
		changed: make(chan struct{}),
	}
}

// admit reserves ownership before work starts. Phase rejection takes precedence
// over duplicate/retired identity rejection once sealed. Rejected admission
// does not authorize work and does not create an outstanding producer.
func (s *recordSession) admit(id string) (*recordSessionProducer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return nil, errRecordSessionSealed
	}
	if id == "" {
		return nil, errRecordSessionOwner
	}
	if owner, exists := s.owners[id]; exists {
		if owner.retired {
			return nil, errRecordSessionRetired
		}
		return nil, errRecordSessionDuplicate
	}
	owner := &recordSessionOwner{}
	s.owners[id] = owner
	s.pending++
	return &recordSessionProducer{session: s, owner: owner}, nil
}

// retire removes future addressability, not ownership of unfinished work.
// Repeated retirement succeeds; a never-admitted identity is an error.
func (s *recordSession) retire(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	owner, exists := s.owners[id]
	if !exists {
		return errRecordSessionUnknown
	}
	owner.retired = true
	return nil
}

// seal is idempotent and permanently closes admission.
func (s *recordSession) seal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sealed {
		s.sealed = true
		s.signalLocked()
	}
}

// finish releases this producer exactly once, even after handle retirement or
// session failure. A rejected repeat cannot overwrite an accepted completion.
// Failure does not forget other outstanding ownership.
func (p *recordSessionProducer) finish(err error) error {
	s := p.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.owner.finished {
		return errRecordSessionFinished
	}
	p.owner.finished = true
	s.pending--
	if err != nil {
		s.failLocked(err)
	} else {
		s.signalLocked()
	}
	return nil
}

// join requires an explicit seal and a non-nil context. The first terminal
// result is immutable across all joiners. A join returning cancellation first
// records a terminal session failure; late finishes cannot repair it.
// Completion/cancellation races are linearized under mu. A previously committed
// terminal result is replayed, without sleeps or a fresh join operation.
// An error is not evidence that all producers have stopped. A nil result proves
// only bookkeeping completion, never transport delivery or output cleanliness.
func (s *recordSession) join(ctx context.Context) error {
	if ctx == nil {
		return errRecordSessionContext
	}
	for {
		s.mu.Lock()
		if !s.sealed {
			s.mu.Unlock()
			return errRecordSessionOpen
		}
		if s.terminal {
			err := s.failure
			s.mu.Unlock()
			return err
		}
		if err := ctx.Err(); err != nil {
			s.failLocked(err)
			err = s.failure
			s.mu.Unlock()
			return err
		}
		if s.pending == 0 {
			s.terminal = true
			s.signalLocked()
			s.mu.Unlock()
			return nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
	}
}

func (s *recordSession) failLocked(err error) {
	if !s.terminal {
		s.sealed = true
		s.terminal = true
		s.failure = err
		s.signalLocked()
	}
}

func (s *recordSession) signalLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}
