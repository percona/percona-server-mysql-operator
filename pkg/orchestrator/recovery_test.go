package orchestrator

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
)

func TestRecoveryStarted(t *testing.T) {
	t.Run("reads the time orchestrator minted the uid at", func(t *testing.T) {
		r := Recovery{UID: "1790099186112781103:18f712a4f32216643037d562db8bb7c839f7665c039fa5968b2f21b8220abb1b"}

		started, ok := r.Started()

		require.True(t, ok)
		assert.Equal(t, time.Unix(0, 1790099186112781103), started)
	})

	t.Run("a uid without a timestamp", func(t *testing.T) {
		_, ok := Recovery{UID: "not-a-token"}.Started()

		assert.False(t, ok)
	})
}

func TestRecoveryDecodesAuditEntry(t *testing.T) {
	body := `[{"Id":5,"UID":"1790099186112781103:18f7","AnalysisEntry":{"AnalyzedInstanceKey":{"Hostname":"cluster1-mysql-1.cluster1-mysql.ps-18299","Port":3306},"Analysis":"DeadMaster","CommandHint":""},"IsActive":true,"IsSuccessful":true,"Acknowledged":false,"RecoveryEndTimestamp":"2026-09-22 18:06:27"}]`

	var recs []Recovery
	require.NoError(t, json.Unmarshal([]byte(body), &recs))

	require.Len(t, recs, 1)
	assert.Equal(t, "1790099186112781103:18f7", recs[0].UID)
	assert.Equal(t, "cluster1-mysql-1.cluster1-mysql.ps-18299", recs[0].Analysis.FailedKey.Hostname)
	assert.True(t, recs[0].IsActive)
	assert.True(t, recs[0].Ended())
}

func TestParseClaims(t *testing.T) {
	assert.Equal(t, []string{"1:a", "2:b"}, parseClaims("1:a\n\n2:b\n"))
	assert.Empty(t, parseClaims(""))
}

func TestParseFailovers(t *testing.T) {
	got, err := parseFailovers("cluster1-mysql-0 2026-12-09T10:00:00.5Z 1h0m0s Abort\n\n" +
		"cluster1-mysql-1 2026-12-09T11:00:00Z 30m0s ForceWithPossibleDataLoss cluster1-mysql-2\n")
	require.NoError(t, err)
	assert.Equal(t, map[string]Failover{
		"cluster1-mysql-0": {
			FirstSeen: time.Date(2026, 12, 9, 10, 0, 0, 5e8, time.UTC),
			Timeout:   time.Hour,
			Policy:    apiv1.FailoverPolicyAbort,
		},
		"cluster1-mysql-1": {
			FirstSeen: time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC),
			Timeout:   30 * time.Minute,
			Policy:    apiv1.FailoverPolicyForce,
			Candidate: "cluster1-mysql-2",
		},
	}, got)

	got, err = parseFailovers("")
	require.NoError(t, err)
	assert.Empty(t, got)

	_, err = parseFailovers("cluster1-mysql-0 2026-12-09T10:00:00Z\n")
	assert.EqualError(t, err, `unexpected line "cluster1-mysql-0 2026-12-09T10:00:00Z"`)

	_, err = parseFailovers("cluster1-mysql-0 2026-12-09T10:00:00Z 1h0m0s Abort cluster1-mysql-1 extra\n")
	assert.EqualError(t, err, `unexpected line "cluster1-mysql-0 2026-12-09T10:00:00Z 1h0m0s Abort cluster1-mysql-1 extra"`)

	_, err = parseFailovers("cluster1-mysql-0 yesterday 1h0m0s Abort\n")
	assert.EqualError(t, err, `parse first seen of cluster1-mysql-0: parsing time "yesterday" as "2006-01-02T15:04:05.999999999Z07:00": cannot parse "yesterday" as "2006"`)

	_, err = parseFailovers("cluster1-mysql-0 2026-12-09T10:00:00Z forever Abort\n")
	assert.EqualError(t, err, `parse timeout of cluster1-mysql-0: time: invalid duration "forever"`)

	_, err = parseFailovers("cluster1-mysql-0 2026-12-09T10:00:00Z 1h0m0s Retry\n")
	assert.EqualError(t, err, `unknown policy "Retry" of cluster1-mysql-0`)
}

func TestUnacknowledgedRecoveriesEndpoint(t *testing.T) {
	assert.Equal(t, "api/audit-recovery/alias/cluster1.ps-18299?unacknowledged=true", unacknowledgedRecoveriesEndpoint("cluster1.ps-18299"))
}
