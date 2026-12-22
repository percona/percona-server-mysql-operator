package mysql

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"

	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

const (
	BootstrapFailureIncompatibleTables = "IncompatibleTables"
	BootstrapFailureMessageMaxBytes    = 896

	terminationMessageMaxBytes = 1024
	conditionReasonMaxBytes    = 1024
)

var ErrBootstrapFailureTooLong = errors.New("bootstrap failure does not fit in the termination message")

type BootstrapFailure struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func (f *BootstrapFailure) Error() string {
	return f.Reason + ": " + f.Message
}

func (f *BootstrapFailure) TerminationMessage() ([]byte, error) {
	cut := len(f.Message)
	for {
		b, err := encodeBootstrapFailure(BootstrapFailure{Reason: f.Reason, Message: util.Truncate(f.Message, cut)})
		if err != nil {
			return nil, err
		}
		if len(b) <= terminationMessageMaxBytes {
			return b, nil
		}
		if cut == 0 {
			return nil, ErrBootstrapFailureTooLong
		}
		cut = min(cut-1, cut*terminationMessageMaxBytes/len(b))
	}
}

func encodeBootstrapFailure(f BootstrapFailure) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(f); err != nil {
		return nil, fmt.Errorf("marshal bootstrap failure: %w", err)
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

func ParseBootstrapFailure(message string) (*BootstrapFailure, bool) {
	f := new(BootstrapFailure)
	if err := json.Unmarshal([]byte(message), f); err != nil {
		return nil, false
	}
	if len(f.Reason) > conditionReasonMaxBytes || len(metav1validation.IsValidConditionReason(f.Reason)) > 0 {
		return nil, false
	}
	return f, true
}
