package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
)

const (
	eventHeaderLen = 19
	checksumLen    = 4

	rotateEventType = 4
	fdeEventType    = 15

	// Marks an event the replica's receiver synthesized rather than one the source wrote.
	logEventArtificialF = 0x0020
	// marks an event the replica wrote to its relay log itself, like the Rotate closing one
	logEventRelayLogF = 0x0040

	binlogStartPos = 4

	maxFDESize = 1 << 16
)

var (
	errNoFDE   = errors.New("no format description event")
	errNoEvent = errors.New("no whole event")
)

type sourceHeader struct {
	serverID    uint32
	checksummed bool
}

func readSourceHeader(path string) (sourceHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return sourceHeader{}, err
	}
	defer f.Close() //nolint:errcheck

	name := filepath.Base(path)

	if err := consumeBinlogMagic(f); err != nil {
		return sourceHeader{}, fmt.Errorf("%w: %s: %w", errNoFDE, name, err)
	}

	header := make([]byte, eventHeaderLen)
	if _, err := io.ReadFull(f, header); err != nil {
		return sourceHeader{}, fmt.Errorf("%w: %s is shorter than one event: %w", errNoFDE, name, err)
	}
	if header[4] != fdeEventType {
		return sourceHeader{}, fmt.Errorf("%w: %s starts with event type %d", errNoFDE, name, header[4])
	}

	size := binary.LittleEndian.Uint32(header[9:13])
	if size < eventHeaderLen+1+checksumLen || size > maxFDESize {
		return sourceHeader{}, fmt.Errorf("%w: %s declares a %d byte event", errNoFDE, name, size)
	}

	event := make([]byte, size)
	copy(event, header)
	if _, err := io.ReadFull(f, event[eventHeaderLen:]); err != nil {
		return sourceHeader{}, fmt.Errorf("%w: %s is truncated inside its first event: %w", errNoFDE, name, err)
	}

	return sourceHeader{
		serverID:    binary.LittleEndian.Uint32(header[5:9]),
		checksummed: event[size-checksumLen-1] == 1,
	}, nil
}

func rotateEvent(logName string, pos uint64, h sourceHeader) []byte {
	size := eventHeaderLen + 8 + len(logName)
	if h.checksummed {
		size += checksumLen
	}

	e := make([]byte, size)
	e[4] = rotateEventType
	binary.LittleEndian.PutUint32(e[5:9], h.serverID)
	binary.LittleEndian.PutUint32(e[9:13], uint32(size))
	binary.LittleEndian.PutUint16(e[17:19], logEventArtificialF)
	binary.LittleEndian.PutUint64(e[eventHeaderLen:], pos)
	copy(e[eventHeaderLen+8:], logName)

	if h.checksummed {
		binary.LittleEndian.PutUint32(e[size-checksumLen:], crc32.ChecksumIEEE(e[:size-checksumLen]))
	}

	return e
}

func appendRotate(w io.Writer, sourceLog string) error {
	name := filepath.Base(sourceLog)

	h, err := readSourceHeader(sourceLog)
	if err != nil {
		if errors.Is(err, errNoFDE) {
			log.Printf("WARNING: appending %s without a Rotate event: %v", name, err)
			return nil
		}

		return err
	}

	n, err := w.Write(rotateEvent(name, binlogStartPos, h))
	if err != nil {
		return err
	}

	log.Printf("written %d bytes of Rotate event for %s", n, name)

	return nil
}

// eventHeader reads the source's server id and checksum setting off the event at
// at, for a log cut mid-file that has no format description event to read them from
func eventHeader(path string, at int64) (sourceHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return sourceHeader{}, err
	}
	defer f.Close() //nolint:errcheck

	name := filepath.Base(path)

	header := make([]byte, eventHeaderLen)
	if _, err := f.ReadAt(header, at); err != nil {
		return sourceHeader{}, fmt.Errorf("%s has %w at %d: %w", name, errNoEvent, at, err)
	}

	size := int64(binary.LittleEndian.Uint32(header[9:13]))
	if size < eventHeaderLen {
		return sourceHeader{}, fmt.Errorf("%s has %w at %d: it declares %d bytes", name, errNoEvent, at, size)
	}

	h := sourceHeader{serverID: binary.LittleEndian.Uint32(header[5:9])}

	// a format description event names its checksum algorithm, and the CRC on
	// disk does not cover the in-use flag mysqld sets on an open log
	if header[4] == fdeEventType {
		if size < eventHeaderLen+1+checksumLen || size > maxFDESize {
			return sourceHeader{}, fmt.Errorf("%s has %w at %d: a format description event of %d bytes", name, errNoEvent, at, size)
		}
		event := make([]byte, size)
		if _, err := f.ReadAt(event, at); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return sourceHeader{}, fmt.Errorf("%s has %w at %d: %w", name, errNoEvent, at, err)
		}
		h.checksummed = event[size-checksumLen-1] == 1

		return h, nil
	}

	// an event too short to carry a checksum carries none
	body := size - checksumLen
	if body < eventHeaderLen {
		body = size
	}

	crc := crc32.NewIEEE()
	n, err := io.Copy(crc, io.NewSectionReader(f, at, body))
	if err == nil && n < body {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return sourceHeader{}, fmt.Errorf("%s has %w at %d: %w", name, errNoEvent, at, err)
	}

	if body == size {
		return h, nil
	}

	trailer := make([]byte, checksumLen)
	if _, err := f.ReadAt(trailer, at+body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return sourceHeader{}, fmt.Errorf("%s has %w at %d: %w", name, errNoEvent, at, err)
	}
	h.checksummed = binary.LittleEndian.Uint32(trailer) == crc.Sum32()

	return h, nil
}

// appendFirstRotate names where the first source log, cut mid-file, starts in
// the source's binary log
func appendFirstRotate(w io.Writer, sourceLog string, at sourceCoord) error {
	name := filepath.Base(sourceLog)

	h, err := eventHeader(sourceLog, 0)
	if err != nil {
		if errors.Is(err, errNoEvent) {
			log.Printf("WARNING: appending %s without a Rotate event: %v", name, err)
			return nil
		}

		return err
	}

	n, err := w.Write(rotateEvent(at.File, at.Pos, h))
	if err != nil {
		return err
	}

	log.Printf("written %d bytes of Rotate event for %s", n, at)

	return nil
}
