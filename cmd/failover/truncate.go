package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/percona/percona-server-mysql-operator/pkg/mysql/gtid"
)

var (
	errTornBinlog = errors.New("binary log ends inside an event")
	errOrphanTail = errors.New("the fetched logs start inside a transaction whose start the relay logs do not hold")
)

// trimSourceLogs cuts every staged log back to the end of its last complete
// transaction and returns the GTIDs of the transactions left in them
func trimSourceLogs(sourceLogs []string, incomplete *incompleteTx, dropOrphan bool) (gtids string, dropped int64, err error) {
	scans := make([]logScan, 0, len(sourceLogs))
	set := make(gtid.Set)

	for i, path := range sourceLogs {
		// The first log is cut at the position the replica had already read, which
		// is an event boundary. Every later one is a whole file behind a magic number.
		var start int64
		first := incomplete
		if i > 0 {
			start, first = binlogStartPos, nil
		}

		scan, err := scanLog(path, start, first)
		if err != nil {
			return "", 0, err
		}

		// only the source's last write can be torn; anything else is a log we cannot trust.
		if i < len(sourceLogs)-1 {
			name := filepath.Base(path)
			if torn := scan.size - scan.eventsEnd; torn > 0 {
				return "", 0, fmt.Errorf("%w: %s has %d byte(s) after its last complete event", errTornBinlog, name, torn)
			}
			if scan.openTx != nil {
				return "", 0, fmt.Errorf("%w: %s ends inside transaction %s", errTornBinlog, name, scan.openTx)
			}
		}

		if i == 0 && scan.orphan > 0 && !dropOrphan {
			return "", 0, fmt.Errorf("%w: %s holds %d byte(s) of it", errOrphanTail, filepath.Base(path), scan.orphan)
		}

		set.AddSet(scan.gtids)
		scans = append(scans, scan)
	}

	for i, scan := range scans {
		name := filepath.Base(sourceLogs[i])
		var head int64
		if i == 0 {
			head = scan.orphan
		}

		if scan.keep == scan.size && head == 0 {
			if scan.openTx != nil {
				log.Printf("WARNING: %s holds none of the rest of transaction %s, so the relay log keeps only its start", name, scan.openTx)
			}
			continue
		}

		if head > 0 {
			// only a splice of an earlier attempt leaves the receiver inside a
			// transaction trailingIncompleteTx does not find, and that splice relayed it whole
			log.Printf("WARNING: dropping %d byte(s) of a transaction an earlier attempt already relayed from the head of %s", head, name)
		}
		if torn := scan.size - scan.eventsEnd; torn > 0 {
			// The source died writing these, so they are a transaction it never
			// committed and never sent anywhere.
			log.Printf("WARNING: dropping %d byte(s) of a partial event from the end of %s", torn, name)
		}
		if scan.openTx != nil {
			log.Printf("WARNING: dropping incomplete transaction %s from the end of %s", scan.openTx, name)
		}
		if scan.stopped {
			log.Printf("Dropping the Stop event from the end of %s: the source shut down cleanly", name)
		}

		if head > 0 {
			if err := cutLog(sourceLogs[i], head, max(scan.keep, head)); err != nil {
				return "", 0, fmt.Errorf("drop the head of %s: %w", name, err)
			}
			dropped = head
			continue
		}

		if err := os.Truncate(sourceLogs[i], scan.keep); err != nil {
			return "", 0, fmt.Errorf("truncate %s: %w", name, err)
		}
	}

	return set.String(), dropped, nil
}

// cutLog rewrites path to hold only its bytes in [from, to)
func cutLog(path string, from, to int64) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close() //nolint:errcheck

	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck

	if _, err := io.Copy(tmp, io.NewSectionReader(src, from, to-from)); err != nil {
		tmp.Close() //nolint:errcheck
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), path)
}

// isTxBodyEvent reports whether an event of type t only appears inside a transaction
func isTxBodyEvent(t byte) bool {
	switch t {
	case queryEventType, intvarEventType, appendBlockEventType, deleteFileEventType, randEventType,
		userVarEventType, xidEventType, beginLoadQueryEventType, executeLoadQueryEventType, tableMapEventType,
		writeRowsV1EventType, updateRowsV1EventType, deleteRowsV1EventType, rowsQueryEventType,
		writeRowsEventType, updateRowsEventType, deleteRowsEventType, xaPrepareEventType, partialUpdateRowsEventType,
		transactionPayloadEventType:
		return true
	}

	return false
}

// incompleteTx is the transaction the receiver was in the middle of when the source
// went away: the relay log holds its GTID event and some of its events, and the
// fetch starts at the rest
type incompleteTx struct {
	gtidEvent
	// received is how many of its bytes the relay log already holds
	received int64
}

// trailingIncompleteTx finds the transaction the closed relay logs end inside of:
// it takes the start of the last transaction in them and decides from the
// receiver's position whether all of it was received
func trailingIncompleteTx(relayLogs relayIndex, applierLog string, sourcePos uint64) (*incompleteTx, error) {
	target, err := relayLogs.lastClosed()
	if err != nil {
		return nil, err
	}

	// no transaction the applier has yet to finish starts before its log
	oldest := relayLogs.place(applierLog)
	if oldest < 0 {
		return nil, fmt.Errorf("the index does not list the applier's relay log %q", applierLog)
	}
	// body events in the later logs continue the transaction: a rotation split it,
	// or the splice of an earlier attempt relayed its rest
	var later int64
	for i := relayLogs.place(target); i >= oldest; i-- {
		tx, settled, body, err := lastRelayedTx(relayLogs[i])
		if err != nil {
			return nil, err
		}
		if !settled {
			later += body
			continue
		}
		if tx == nil {
			return nil, nil
		}

		// the receiver's position does not move for what a splice relayed
		if int64(tx.gtidLen)+body+later >= int64(tx.txLen) {
			return nil, nil
		}

		// log_pos is 32 bits, so this wraps along with it past 4GiB
		received := int64(uint32(sourcePos) - tx.sourceAt)

		// transaction is complete
		if received >= int64(tx.txLen) {
			return nil, nil
		}

		if received < int64(tx.gtidLen) {
			return nil, fmt.Errorf("%s ends inside transaction %s, which starts at source position %d, but the receiver read up to %d, short of its GTID event",
				filepath.Base(relayLogs[i]), tx, tx.sourceAt, sourcePos)
		}

		return &incompleteTx{gtidEvent: tx.gtidEvent, received: received}, nil
	}

	return nil, nil
}

// relayedTx is a transaction a relay log holds the start of
type relayedTx struct {
	gtidEvent
	gtidLen uint32
	// sourceAt is where it starts in the source's binary log, wrapped to 32 bits
	// like log_pos
	sourceAt uint32
}

// lastRelayedTx finds the last transaction path holds the start of; settled is
// false when path says nothing about it, holding no transaction start and no
// sign that the source moved on, and tx is nil when the one there cannot be
// open: it has no GTID, or the source sent a Rotate after it. body is how many
// bytes of transaction body events follow that start, or the whole log holds
// when it is not settled
//
// it reads only the headers of the other events and seeks past large bodies,
// as a relay log may be as large as max_relay_log_size
func lastRelayedTx(path string) (tx *relayedTx, settled bool, body int64, err error) {
	name := filepath.Base(path)

	f, err := os.Open(path)
	if err != nil {
		return nil, false, 0, err
	}
	defer f.Close() //nolint:errcheck

	fi, err := f.Stat()
	if err != nil {
		return nil, false, 0, err
	}

	if _, err := f.Seek(binlogStartPos, io.SeekStart); err != nil {
		return nil, false, 0, err
	}

	r := bufio.NewReader(f)
	header := make([]byte, eventHeaderLen)
	at := int64(binlogStartPos)
	gtidAt, gtidLen := int64(-1), int64(0)

	for {
		if _, err := io.ReadFull(r, header); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}

			return nil, false, 0, fmt.Errorf("read %s: %w", name, err)
		}

		eventSize := int64(binary.LittleEndian.Uint32(header[9:13]))
		// a crash between writing the header and the body tears the last event
		if eventSize < eventHeaderLen || at+eventSize > fi.Size() {
			break
		}

		switch t := header[4]; {
		case t == gtidEventType || t == taggedGTIDEventType:
			gtidAt, gtidLen, settled, body = at, eventSize, true, 0
		case t == anonymousGTIDEventType:
			gtidAt, settled, body = -1, true, 0
		case t == rotateEventType:
			// the source sends one only between transactions: it moved to its next
			// log, or the receiver reconnected and asks for the transaction again
			if binary.LittleEndian.Uint16(header[17:19])&logEventRelayLogF == 0 {
				gtidAt, settled, body = -1, true, 0
			}
		case isTxBodyEvent(t):
			body += eventSize
		}

		at += eventSize
		if body := int(eventSize - eventHeaderLen); body <= r.Buffered() {
			if _, err := r.Discard(body); err != nil {
				return nil, false, 0, fmt.Errorf("read %s: %w", name, err)
			}
		} else {
			if _, err := f.Seek(at, io.SeekStart); err != nil {
				return nil, false, 0, fmt.Errorf("seek %s: %w", name, err)
			}
			r.Reset(f)
		}
	}

	if gtidAt < 0 {
		return nil, settled, body, nil
	}

	if gtidLen > maxGTIDEventSize {
		return nil, false, 0, fmt.Errorf("%s: GTID event at %d declares %d bytes", name, gtidAt, gtidLen)
	}

	event := make([]byte, gtidLen)
	if _, err := f.ReadAt(event, gtidAt); err != nil {
		return nil, false, 0, fmt.Errorf("read %s: %w", name, err)
	}

	parse := parseGTIDEvent
	if event[4] == taggedGTIDEventType {
		parse = parseTaggedGTIDEvent
	}
	ev, err := parse(event, new(sidCache))
	if err != nil {
		return nil, false, 0, fmt.Errorf("%s at %d: %w", name, gtidAt, err)
	}

	logPos := binary.LittleEndian.Uint32(event[13:17])
	if logPos == 0 {
		return nil, false, 0, fmt.Errorf("%s: GTID event at %d has no source position", name, gtidAt)
	}

	return &relayedTx{gtidEvent: ev, gtidLen: uint32(gtidLen), sourceAt: logPos - uint32(gtidLen)}, true, body, nil
}

type logScan struct {
	size int64
	// eventsEnd is where the last complete event ends
	eventsEnd int64
	// keep is how much of the log the relay log may take: up to eventsEnd, less a
	// trailing Stop event or a transaction that never got its last bytes.
	keep    int64
	stopped bool
	openTx  *gtidEvent
	// gtids are those of the complete transactions
	gtids gtid.Set
	// orphan is how many bytes at start belong to a transaction whose GTID event
	// came before it; only counted with no incomplete transaction
	orphan int64
}

// scanLog walks the events in path, which begin at start: a whole binary log
// carries a magic number first. incomplete, if any, is the transaction the events
// at start belong to.
func scanLog(path string, start int64, incomplete *incompleteTx) (logScan, error) {
	name := filepath.Base(path)

	f, err := os.Open(path)
	if err != nil {
		return logScan{}, err
	}
	defer f.Close() //nolint:errcheck

	fi, err := f.Stat()
	if err != nil {
		return logScan{}, err
	}

	scan := logScan{size: fi.Size(), gtids: make(gtid.Set)}
	if scan.size < start {
		return logScan{}, fmt.Errorf("%s is %d byte(s), shorter than a binary log header", name, scan.size)
	}

	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return logScan{}, err
	}

	r := bufio.NewReader(f)
	header := make([]byte, eventHeaderLen)
	event := make([]byte, maxGTIDEventSize)
	var sids sidCache
	end := start

	var lastType byte
	var lastAt int64
	var lastTx gtidEvent
	var lastTxAt int64

	firstGTIDAt := int64(-1)
	var bodyBeforeGTID bool

	hasTx, inIncomplete := incomplete != nil, incomplete != nil
	if inIncomplete {
		lastTx, lastTxAt = incomplete.gtidEvent, start-incomplete.received
	}

	for {
		if _, err := io.ReadFull(r, header); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}

			return logScan{}, fmt.Errorf("read %s: %w", name, err)
		}

		eventSize := int64(binary.LittleEndian.Uint32(header[9:13]))
		if eventSize < eventHeaderLen || end+eventSize > scan.size {
			break
		}

		// the incomplete transaction's rest must end on an event boundary and be
		// followed by nothing that needs a GTID event of its own
		if inIncomplete {
			txEnd := lastTxAt + int64(lastTx.txLen)
			switch {
			case end < txEnd && end+eventSize > txEnd:
				return logScan{}, fmt.Errorf("%s: the rest of transaction %s should end at %d, inside the event from %d to %d",
					name, lastTx, txEnd, end, end+eventSize)
			case end == txEnd:
				if isTxBodyEvent(header[4]) {
					return logScan{}, fmt.Errorf("%s: the rest of transaction %s ends at %d, but transaction events follow it with no GTID event",
						name, lastTx, txEnd)
				}
				inIncomplete = false
			}
		}

		switch header[4] {
		case gtidEventType, taggedGTIDEventType:
			if eventSize > maxGTIDEventSize {
				return logScan{}, fmt.Errorf("%s: GTID event at %d declares %d bytes", name, end, eventSize)
			}

			e := event[:eventSize]
			copy(e, header)
			if _, err := io.ReadFull(r, e[eventHeaderLen:]); err != nil {
				return logScan{}, fmt.Errorf("read %s: %w", name, err)
			}

			parse := parseGTIDEvent
			if header[4] == taggedGTIDEventType {
				parse = parseTaggedGTIDEvent
			}
			ev, err := parse(e, &sids)
			if err != nil {
				return logScan{}, fmt.Errorf("%s at %d: %w", name, end, err)
			}

			// the rest of the incomplete transaction must be exactly what precedes this
			if inIncomplete && lastTxAt+int64(lastTx.txLen) != end {
				return logScan{}, fmt.Errorf("%s: the rest of transaction %s should end at %d, but the next transaction starts at %d",
					name, lastTx, lastTxAt+int64(lastTx.txLen), end)
			}
			inIncomplete = false

			if hasTx {
				scan.gtids.Add(lastTx.sid, lastTx.tag, int64(lastTx.gno))
			}
			if firstGTIDAt < 0 {
				firstGTIDAt = end
			}
			lastTx, lastTxAt, hasTx = ev, end, true
		case anonymousGTIDEventType:
			return logScan{}, fmt.Errorf("%w: %s holds an anonymous GTID at %d, so the source does not use GTIDs", errUnsupportedGTID, name, end)
		default:
			if firstGTIDAt < 0 && isTxBodyEvent(header[4]) {
				bodyBeforeGTID = true
			}
			if _, err := io.CopyN(io.Discard, r, eventSize-eventHeaderLen); err != nil {
				return logScan{}, fmt.Errorf("read %s: %w", name, err)
			}
		}

		lastType, lastAt = header[4], end
		end += eventSize
	}

	scan.eventsEnd, scan.keep = end, end

	if incomplete == nil && bodyBeforeGTID {
		// with no GTID event the whole log, torn end included, is the orphan
		scan.orphan = scan.size - start
		if firstGTIDAt >= 0 {
			scan.orphan = firstGTIDAt - start
		}
	}

	if hasTx {
		if lastTxAt+int64(lastTx.txLen) > end {
			scan.openTx = &lastTx
			scan.keep = max(lastTxAt, start)
		} else {
			scan.gtids.Add(lastTx.sid, lastTx.tag, int64(lastTx.gno))
		}
	}

	// A Stop event is the last thing a source writes before shutting down.
	if lastType == stopEventType && scan.openTx == nil {
		scan.stopped, scan.keep = true, lastAt
	}

	return scan, nil
}
