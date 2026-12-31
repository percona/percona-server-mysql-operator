package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/errors"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	failoverlock "github.com/percona/percona-server-mysql-operator/cmd/internal/failover"
	"github.com/percona/percona-server-mysql-operator/pkg/orchestrator"
)

const (
	gateLock = "failover.lock"
	claimDir = "claim"
	seenDir  = "seen"

	candidateDir = "candidate"

	// claimIdle is how long a claim outlives its last heartbeat. The hook beats
	// while it runs, so a claim nobody touched for this long belongs to a
	// recovery whose post hook never came: orchestrator lost it, to a crash or
	// a leadership change, between the hook and the promotion. Long enough to
	// outlast the regroup that follows the hook, short enough not to strand the
	// cluster.
	claimIdle = orchestrator.RecoveryClaimIdle
	claimBeat = 10 * time.Second

	// seenIdle bounds how long a first-seen mark outlives the attempts that
	// refresh it. Orchestrator reports a failure that persists every few
	// seconds, so a mark nobody refreshed for this long belongs to a failure
	// that ended without the hook noticing, such as a cluster repaired by hand. Without the bound the next, unrelated failure
	// of the same source would start with its timeout already spent.
	seenIdle = time.Hour

	notifiedDir = "notified"

	// notifyInterval keeps a blocked failover, which orchestrator retries every
	// few seconds, from turning into a flood of identical events.
	notifyInterval = 5 * time.Minute
)

var errClaimed = errors.New("another recovery of this source is in flight")

// gate lets one orchestrator recovery per dead source past the hook at a time.
//
// Orchestrator registers a fresh recovery for a failure that persists as soon
// as the previous one is over or acknowledged, and each one runs this hook. Every recovery that
// gets a successful hook goes on to pick a candidate and promote it, so letting
// a second one through while the first is between its hook and its promotion
// ends with two promotions, and they need not agree.
//
// A claim on the source is taken at hook entry and held until the recovery's
// post hook releases it, or until the hook exits non-zero, which orchestrator
// answers by abandoning that recovery without a post hook. A hook that finds
// the source claimed fails at once: orchestrator drops its recovery and
// registers another one later.
type gate struct {
	dir       string
	claimIdle time.Duration
	beat      time.Duration
	idle      time.Duration
}

func newGate() *gate {
	return &gate{dir: orchestrator.HandlerStateDir, claimIdle: claimIdle, beat: claimBeat, idle: seenIdle}
}

func (g *gate) enter() (func(), error) {
	if err := os.MkdirAll(g.dir, 0o755); err != nil {
		return nil, errors.Wrapf(err, "create %s", g.dir)
	}

	f, err := failoverlock.Lock(filepath.Join(g.dir, gateLock))
	if err != nil {
		return nil, err
	}

	return func() { f.Close() }, nil //nolint:errcheck
}

// claim takes the source for the recovery uid, or fails with errClaimed while
// another recovery holds it. A claim gone idle is taken over.
func (g *gate) claim(source, uid string) error {
	release, err := g.enter()
	if errors.Is(err, failoverlock.ErrLocked) {
		return errClaimed
	}
	if err != nil {
		return err
	}
	defer release()

	holder, age, ok, err := g.holder(source)
	if err != nil {
		return err
	}
	if ok && age < g.claimIdle {
		return errors.Wrapf(errClaimed, "recovery %q has held %s for %s", holder, source, age.Truncate(time.Second))
	}

	return g.write(claimDir, source, []byte(uid))
}

// holder returns the recovery holding the claim on source and how long ago it
// last beat, or false when there is no claim.
func (g *gate) holder(source string) (string, time.Duration, bool, error) {
	age, ok, err := g.markAge(claimDir, source)
	if err != nil || !ok {
		return "", 0, false, err
	}

	path, err := g.markPath(claimDir, source)
	if err != nil {
		return "", 0, false, err
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", 0, false, errors.Wrapf(err, "read %s", path)
	}

	return strings.TrimSpace(string(content)), age, true, nil
}

// keepClaim beats the claim on source until the returned func is called,
// which also waits for the last beat to land. The hook keeps its claim for as
// long as it runs, so only a claim whose hook has exited can go idle.
func (g *gate) keepClaim(ctx context.Context, source string) (stop func()) {
	return g.keep(ctx, func() {
		if err := g.touch(claimDir, source); err != nil {
			log.Error(err, "failed to keep the claim", "source", source)
		}
	})
}

// keepSeen keeps the first-seen mark of source from going idle while an
// attempt runs, which may take longer than the idle bound. Only call it once
// the attempt has its own mark: a stale one must not be revived.
func (g *gate) keepSeen(ctx context.Context, source string) (stop func()) {
	return g.keep(ctx, func() {
		if err := g.refreshSeen(source); err != nil {
			log.Error(err, "failed to keep the failover timeout", "source", source)
		}
	})
}

// keep calls beat every g.beat until the returned func is called, which also
// waits for the last beat to land.
func (g *gate) keep(ctx context.Context, beat func()) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)

		ticker := time.NewTicker(g.beat)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				beat()
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

// release drops the claim on source if uid holds it, and reports whether it
// did. A claim held by another recovery is left alone: that one took over
// after this one went idle, and it is the one still in flight.
func (g *gate) release(source, uid string) (bool, error) {
	release, err := g.enter()
	if err != nil {
		return false, err
	}
	defer release()

	holder, _, ok, err := g.holder(source)
	if err != nil || !ok {
		return false, err
	}
	if holder != uid {
		return false, nil
	}

	path, err := g.markPath(claimDir, source)
	if err != nil {
		return false, err
	}

	return true, errors.Wrapf(ignoreNotExist(os.Remove(path)), "remove %s", path)
}

// markPath refuses anything that is not a bare host name. The source comes from
// orchestrator's {failedHost} substitution and is used as a file name.
func (g *gate) markPath(dir, source string) (string, error) {
	if source == "" || source == "." || source == ".." || strings.ContainsRune(source, filepath.Separator) {
		return "", errors.Errorf("%q is not a host name", source)
	}

	return filepath.Join(g.dir, dir, source), nil
}

// markAge returns how long ago the mark was last touched, or false when there
// is no such mark.
func (g *gate) markAge(dir, source string) (time.Duration, bool, error) {
	path, err := g.markPath(dir, source)
	if err != nil {
		return 0, false, err
	}

	fi, err := os.Stat(path)
	if os.IsNotExist(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, errors.Wrapf(err, "stat %s", path)
	}

	return time.Since(fi.ModTime()), true, nil
}

// seen is the first-seen mark of a source. the attempt that writes it pins
// the timeout and policy for the whole failover: the flags only change with
// orchestrator's config, and a failover judged by two timeouts at once could
// be reported as aborted while it still runs
type seen struct {
	// first is when the failure was first reported; the timeout is measured
	// from it, so it spans every retry orchestrator makes rather than a single
	// attempt: the attempts that leave a cluster stuck are the ones that fail
	// in under a second, over and over
	first   time.Time
	timeout time.Duration
	policy  apiv1.FailoverPolicy
	// sourceUUID is the failed primary's server_uuid, empty if unknown. The
	// first attempt that reads one pins it: a later one may see the pod that
	// replaced it
	sourceUUID string
}

func (s seen) String() string {
	mark := fmt.Sprintf("%s %s %s", s.first.Format(time.RFC3339Nano), s.timeout, s.policy)
	if s.sourceUUID != "" {
		mark += " " + s.sourceUUID
	}

	return mark
}

func parseSeen(content string) (seen, error) {
	fields := strings.Fields(content)
	if len(fields) != 3 && len(fields) != 4 {
		return seen{}, errors.Errorf("want 3 or 4 fields, got %d", len(fields))
	}

	first, err := time.Parse(time.RFC3339Nano, fields[0])
	if err != nil {
		return seen{}, err
	}

	timeout, err := time.ParseDuration(fields[1])
	if err != nil {
		return seen{}, err
	}
	if timeout <= 0 {
		return seen{}, errors.Errorf("timeout must be positive, got %s", timeout)
	}

	policy := apiv1.FailoverPolicy(fields[2])
	if !policy.Valid() {
		return seen{}, errors.Errorf("unknown policy %q", policy)
	}

	mark := seen{first: first, timeout: timeout, policy: policy}
	if len(fields) == 4 {
		mark.sourceUUID = fields[3]
	}

	return mark, nil
}

// firstSeen returns the first-seen mark of this source
func (g *gate) firstSeen(source string) (seen, bool, error) {
	mark, ok, stale, err := g.readSeen(source)
	if err != nil {
		return seen{}, false, err
	}
	if stale {
		return seen{}, false, g.clearSeen(source)
	}

	return mark, ok, nil
}

// readSeen reads the mark without changing it. A mark gone idle or not written
// by this binary is reported as stale.
func (g *gate) readSeen(source string) (mark seen, ok, stale bool, err error) {
	age, exists, err := g.markAge(seenDir, source)
	if err != nil || !exists {
		return seen{}, false, false, err
	}

	// The mark's mtime is the last attempt, its content the first one.
	if age > g.idle {
		return seen{}, false, true, nil
	}

	path, err := g.markPath(seenDir, source)
	if err != nil {
		return seen{}, false, false, err
	}

	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// cleared since the stat
		return seen{}, false, false, nil
	}
	if err != nil {
		return seen{}, false, false, errors.Wrapf(err, "read %s", path)
	}

	mark, err = parseSeen(string(content))
	if err != nil {
		// Not a mark this binary wrote. Starting over beats timing a failure
		// from garbage.
		return seen{}, false, true, nil
	}

	return mark, true, false, nil
}

// markSeen records an attempt at this source and returns the mark of the first
// one, and whether this is it. the first attempt starts the clock with its own
// timeout and policy; later ones leave the mark alone and only keep it from
// going idle, which matters because an attempt may spend most of the budget
// waiting before it gives up
func (g *gate) markSeen(source string, timeout time.Duration, policy apiv1.FailoverPolicy, sourceUUID string) (seen, bool, error) {
	mark, ok, err := g.firstSeen(source)
	if err != nil {
		return seen{}, false, err
	}
	if ok {
		if mark.sourceUUID == "" && sourceUUID != "" {
			mark.sourceUUID = sourceUUID
			if err := g.pinSourceUUID(source, sourceUUID); err != nil {
				return seen{}, false, err
			}
		}
		return mark, false, g.touch(seenDir, source)
	}

	// a new clock is a new failover, which has picked no candidate yet
	if err := g.clearCandidate(source); err != nil {
		return seen{}, false, err
	}

	mark = seen{first: time.Now(), timeout: timeout, policy: policy, sourceUUID: sourceUUID}

	return mark, true, g.write(seenDir, source, []byte(mark.String()))
}

// pinSourceUUID adds the server_uuid to a mark written without one. It appends
// to the existing file, so a clear racing it cannot bring the old clock back.
func (g *gate) pinSourceUUID(source, sourceUUID string) error {
	path, err := g.markPath(seenDir, source)
	if err != nil {
		return err
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.Wrapf(err, "open %s", path)
	}
	defer f.Close() //nolint:errcheck

	_, err = f.WriteString(" " + sourceUUID)

	return errors.Wrapf(err, "write %s", path)
}

// recordCandidate stores the replica an attempt picked to promote and reports
// whether it differs from the one stored before. it is kept apart from the
// first-seen mark, which nothing but markSeen writes, so a clear racing it
// can never bring an old clock back
func (g *gate) recordCandidate(source, candidate string) (bool, error) {
	prev, err := g.candidate(source)
	if err != nil || prev == candidate {
		return false, err
	}

	if err := g.write(candidateDir, source, []byte(candidate)); err != nil {
		return false, err
	}

	return true, nil
}

// candidate returns the replica the latest attempt at source picked, empty
// when none did
func (g *gate) candidate(source string) (string, error) {
	path, err := g.markPath(candidateDir, source)
	if err != nil {
		return "", err
	}

	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", errors.Wrapf(err, "read %s", path)
	}

	return strings.TrimSpace(string(content)), nil
}

func (g *gate) clearCandidate(source string) error {
	path, err := g.markPath(candidateDir, source)
	if err != nil {
		return err
	}

	return errors.Wrapf(ignoreNotExist(os.Remove(path)), "remove %s", path)
}

// refreshSeen keeps an existing mark from going idle. An attempt may itself
// outlast the idle bound, so it cannot go through markSeen on the way out:
// that would take its own mark for a stale one and restart the clock.
func (g *gate) refreshSeen(source string) error {
	path, err := g.markPath(seenDir, source)
	if err != nil {
		return err
	}

	now := time.Now()

	return errors.Wrapf(ignoreNotExist(os.Chtimes(path, now, now)), "touch %s", path)
}

func (g *gate) clearSeen(source string) error {
	path, err := g.markPath(seenDir, source)
	if err != nil {
		return err
	}

	if err := ignoreNotExist(os.Remove(path)); err != nil {
		return errors.Wrapf(err, "remove %s", path)
	}

	return g.clearCandidate(source)
}

// clearAllSeen drops every first-seen mark. A promotion means the cluster has a
// primary again, so nothing that came before it is still being timed.
func (g *gate) clearAllSeen() error {
	for _, dir := range []string{seenDir, candidateDir} {
		path := filepath.Join(g.dir, dir)
		if err := ignoreNotExist(os.RemoveAll(path)); err != nil {
			return errors.Wrapf(err, "remove %s", path)
		}
	}

	return nil
}

// notifyOnce reports whether the caller should record an event of this reason
// for this source, and marks it so the next retries stay quiet for
// notifyInterval. Reasons are tracked apart: a failover that starts waiting
// and times out within the interval reports both.
func (g *gate) notifyOnce(source, reason string) (bool, error) {
	age, ok, err := g.markAge(notifiedPath(reason), source)
	if err != nil {
		return false, err
	}
	if ok && age < notifyInterval {
		return false, nil
	}

	return true, g.markNotified(source, reason)
}

// markNotified keeps notify quiet about this reason for this source for
// notifyInterval.
func (g *gate) markNotified(source, reason string) error {
	return g.touch(notifiedPath(reason), source)
}

func notifiedPath(reason string) string {
	return filepath.Join(notifiedDir, reason)
}

func (g *gate) touch(dir, source string) error {
	return g.write(dir, source, nil)
}

// write creates the mark with the given content, replacing what a previous
// one held, or only bumps its mtime when it already exists and there is
// nothing to write.
func (g *gate) write(dir, source string, content []byte) error {
	path, err := g.markPath(dir, source)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return errors.Wrapf(err, "create %s", filepath.Dir(path))
	}

	if content == nil {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return errors.Wrapf(err, "create %s", path)
		}
		if err := f.Close(); err != nil {
			return errors.Wrapf(err, "close %s", path)
		}
	} else if err := g.replace(path, content); err != nil {
		return err
	}

	// A second failover for the same source has to restart the clock rather than
	// inherit the age of the first one's mark.
	now := time.Now()

	return errors.Wrapf(os.Chtimes(path, now, now), "touch %s", path)
}

func ignoreNotExist(err error) error {
	if os.IsNotExist(err) {
		return nil
	}

	return err
}

// replace swaps the file at path for one holding content in a single rename,
// so readers that do not take the gate lock never see it half written. the
// temporary file goes outside the mark directories, which readers list
func (g *gate) replace(path string, content []byte) error {
	f, err := os.CreateTemp(g.dir, ".mark-*")
	if err != nil {
		return errors.Wrapf(err, "create a temporary file for %s", path)
	}
	defer os.Remove(f.Name()) //nolint:errcheck

	if _, err := f.Write(content); err != nil {
		f.Close() //nolint:errcheck
		return errors.Wrapf(err, "write %s", f.Name())
	}
	if err := f.Close(); err != nil {
		return errors.Wrapf(err, "close %s", f.Name())
	}
	if err := os.Chmod(f.Name(), 0o644); err != nil {
		return errors.Wrapf(err, "chmod %s", f.Name())
	}

	return errors.Wrapf(os.Rename(f.Name(), path), "rename %s to %s", f.Name(), path)
}
