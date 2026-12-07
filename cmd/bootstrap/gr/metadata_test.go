package gr

import "testing"

func TestIncompatibleMetadataOutput(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{
			name:  "shell 26.10 message",
			input: "ERROR: Incompatible Metadata version. The installed metadata version is 2.2.0, but this operation requires the metadata version 2.4.0 or later. Please use the latest mysqlsh to upgrade the metadata. MYSQLSH 51107",
			want:  true,
		},
		{
			name:  "alternate wording",
			input: "Metadata version is not compatible with this version of MySQL Shell",
			want:  true,
		},
		{
			name:  "unrelated error",
			input: "The instance is missing transactions that were purged from all cluster members.",
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := incompatibleMetadataOutput(tc.input); got != tc.want {
				t.Fatalf("incompatibleMetadataOutput() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSQLCount(t *testing.T) {
	t.Parallel()

	n, err := sqlCount(float64(0))
	if err != nil || n != 0 {
		t.Fatalf("sqlCount(0) = %d, %v", n, err)
	}
	n, err = sqlCount(float64(2))
	if err != nil || n != 2 {
		t.Fatalf("sqlCount(2) = %d, %v", n, err)
	}
	if _, err := sqlCount(true); err == nil {
		t.Fatal("sqlCount(bool) expected error")
	}
}
