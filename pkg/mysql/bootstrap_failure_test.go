package mysql

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBootstrapFailureTerminationMessage(t *testing.T) {
	longASCII := strings.Repeat("app.t1, ", 1000)
	longMultibyte := strings.Repeat("ταμπλό", 1000)
	htmlChars := strings.Repeat("<&>", 2000)
	quotes := strings.Repeat(`"`, 3000)

	tests := map[string]struct {
		failure     BootstrapFailure
		wantMessage string
		wantErr     error
	}{
		"short message is kept whole": {
			failure:     BootstrapFailure{Reason: BootstrapFailureIncompatibleTables, Message: "app.t1"},
			wantMessage: "app.t1",
		},
		"empty message": {
			failure: BootstrapFailure{Reason: BootstrapFailureIncompatibleTables},
		},
		"message of the budget a caller builds to is kept whole": {
			failure:     BootstrapFailure{Reason: BootstrapFailureIncompatibleTables, Message: longASCII[:BootstrapFailureMessageMaxBytes]},
			wantMessage: longASCII[:BootstrapFailureMessageMaxBytes],
		},
		"long ascii message is truncated to fill the limit": {
			failure:     BootstrapFailure{Reason: BootstrapFailureIncompatibleTables, Message: longASCII},
			wantMessage: longASCII[:977] + "...",
		},
		"long multibyte message is truncated on a rune boundary": {
			failure:     BootstrapFailure{Reason: BootstrapFailureIncompatibleTables, Message: longMultibyte},
			wantMessage: longMultibyte[:976] + "...",
		},
		"html characters are not escaped": {
			failure:     BootstrapFailure{Reason: BootstrapFailureIncompatibleTables, Message: htmlChars},
			wantMessage: htmlChars[:977] + "...",
		},
		"message that doubles when escaped is shortened until it fits": {
			failure:     BootstrapFailure{Reason: BootstrapFailureIncompatibleTables, Message: quotes},
			wantMessage: quotes[:488] + "...",
		},
		"reason alone exceeds the limit": {
			failure: BootstrapFailure{Reason: strings.Repeat("A", terminationMessageMaxBytes), Message: "app.t1"},
			wantErr: ErrBootstrapFailureTooLong,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := tc.failure.TerminationMessage()
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.LessOrEqual(t, len(got), terminationMessageMaxBytes)

			parsed, ok := ParseBootstrapFailure(string(got))
			require.True(t, ok, "termination message does not parse back: %s", got)
			assert.Equal(t, tc.failure.Reason, parsed.Reason)
			assert.Equal(t, tc.wantMessage, parsed.Message)
			assert.True(t, utf8.ValidString(parsed.Message))
		})
	}
}

func TestParseBootstrapFailure(t *testing.T) {
	tests := map[string]struct {
		message string
		want    *BootstrapFailure
		wantOK  bool
	}{
		"marker": {
			message: `{"reason":"IncompatibleTables","message":"app.t1"}`,
			want:    &BootstrapFailure{Reason: BootstrapFailureIncompatibleTables, Message: "app.t1"},
			wantOK:  true,
		},
		"marker without message": {
			message: `{"reason":"IncompatibleTables"}`,
			want:    &BootstrapFailure{Reason: BootstrapFailureIncompatibleTables},
			wantOK:  true,
		},
		"empty termination message": {
			message: "",
		},
		"plain text termination message": {
			message: "bootstrap failed: connection refused",
		},
		"json without a reason": {
			message: `{"message":"app.t1"}`,
		},
		"json from another writer": {
			message: `{"result":"ok"}`,
		},
		"reason that is not a valid condition reason": {
			message: `{"reason":"incompatible tables","message":"app.t1"}`,
		},
		"reason longer than a condition reason allows": {
			message: `{"reason":"` + strings.Repeat("A", conditionReasonMaxBytes+1) + `","message":"app.t1"}`,
		},
		"truncated json": {
			message: `{"reason":"IncompatibleTables","mess`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := ParseBootstrapFailure(tc.message)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestBootstrapFailureError(t *testing.T) {
	f := &BootstrapFailure{Reason: BootstrapFailureIncompatibleTables, Message: "app.t1"}
	assert.EqualError(t, f, "IncompatibleTables: app.t1")
}
