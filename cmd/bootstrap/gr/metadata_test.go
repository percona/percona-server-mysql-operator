package gr

import (
	"context"
	"testing"

	"github.com/pkg/errors"
)

func TestIsIncompatibleMetadata(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		stderr string
		want   bool
	}{
		"mysqlsh 26.10 incompatible metadata": {
			stderr: "Dba.configureInstance: Incompatible Metadata version. This operation is disallowed because the installed Metadata version 2.2.0 is lower than the required version, 2.4.0. Upgrade the Metadata to remove this restriction. See \\? dba.upgradeMetadata for additional details. (MYSQLSH 51107)",
			want:   true,
		},
		// The message text may change between releases; only the code matters.
		"reworded message, same code": {
			stderr: "ERROR: something completely different (MYSQLSH 51107)",
			want:   true,
		},
		"other mysqlsh error": {
			stderr: "Dba.configureInstance: Access denied for user 'operator' (MYSQLSH 1045)",
			want:   false,
		},
		"longer code with same prefix": {
			stderr: "Dba.configureInstance: oops (MYSQLSH 511070)",
			want:   false,
		},
		"message without code": {
			stderr: "Incompatible Metadata version",
			want:   false,
		},
		"empty": {
			stderr: "",
			want:   false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := isIncompatibleMetadata(tt.stderr); got != tt.want {
				t.Fatalf("isIncompatibleMetadata() = %v, want %v", got, tt.want)
			}
		})
	}
}

type fakeConfigurer struct {
	err   error
	calls int
}

func (f *fakeConfigurer) configureInstance(context.Context, *configureInstanceOpts) error {
	f.calls++
	return f.err
}

func TestConfigureLocal(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		err         error
		wantPending bool
		wantErr     bool
	}{
		"configured": {
			err: nil,
		},
		"incompatible metadata is deferred to upgradeMetadata": {
			err:         errIncompatibleMetadata,
			wantPending: true,
		},
		"wrapped incompatible metadata is still detected": {
			err:         errors.Wrap(errIncompatibleMetadata, "configure"),
			wantPending: true,
		},
		"other errors fail bootstrap": {
			err:     errors.New("configure instance: access denied"),
			wantErr: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeConfigurer{err: tt.err}
			pending, err := configureLocal(context.Background(), f, &configureInstanceOpts{})
			if f.calls != 1 {
				t.Fatalf("configureInstance called %d times, want 1", f.calls)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if pending != tt.wantPending {
				t.Fatalf("pending = %v, want %v", pending, tt.wantPending)
			}
		})
	}
}

func TestIsFirstOrdinal(t *testing.T) {
	t.Parallel()

	if !isFirstOrdinal("gr-big-data-mysql-0.gr-big-data-mysql.ns") {
		t.Fatal("mysql-0 should create the restored cluster")
	}
	if isFirstOrdinal("gr-big-data-mysql-1.gr-big-data-mysql.ns") {
		t.Fatal("mysql-1 should wait for mysql-0")
	}
	// mysql-0 missing from DNS must not promote mysql-1.
	if isFirstOrdinal("gr-big-data-mysql-1") {
		t.Fatal("mysql-1 must never create the restored cluster")
	}
	if isFirstOrdinal("gr-big-data-mysql-10.gr-big-data-mysql.ns") {
		t.Fatal("mysql-10 is not ordinal 0")
	}
	if isFirstOrdinal("not-a-pod") {
		t.Fatal("unparseable host must not create a cluster")
	}
}
