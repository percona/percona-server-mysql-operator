package orchestrator

import (
	"strconv"
	"strings"

	"github.com/pkg/errors"
)

func countGTIDs(gtidSet string) (uint64, error) {
	var total uint64
	for uuidSet := range strings.SplitSeq(gtidSet, ",") {
		uuidSet = strings.TrimSpace(uuidSet)
		if uuidSet == "" {
			continue
		}

		parts := strings.Split(uuidSet, ":")
		if len(parts) < 2 {
			return 0, errors.Errorf("invalid GTID set %q", gtidSet)
		}

		for _, part := range parts[1:] {
			if part == "" || part[0] < '0' || part[0] > '9' {
				continue
			}

			start, end, found := strings.Cut(part, "-")
			s, err := strconv.ParseUint(start, 10, 64)
			if err != nil {
				return 0, errors.Wrapf(err, "parse GTID interval %q", part)
			}
			if !found {
				total++
				continue
			}
			e, err := strconv.ParseUint(end, 10, 64)
			if err != nil {
				return 0, errors.Wrapf(err, "parse GTID interval %q", part)
			}
			if e < s {
				return 0, errors.Errorf("invalid GTID interval %q", part)
			}
			total += e - s + 1
		}
	}

	return total, nil
}

func (i *Instance) gtidCount() uint64 {
	n, err := countGTIDs(i.ExecutedGtidSet)
	if err != nil {
		return 0
	}
	return n
}
