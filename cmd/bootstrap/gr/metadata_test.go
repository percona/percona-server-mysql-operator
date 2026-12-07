package gr

import (
	"testing"

	v "github.com/hashicorp/go-version"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestMetadataTooOldForShell(t *testing.T) {
	t.Parallel()

	shell2610 := v.Must(v.NewVersion("26.10.0"))
	shell84 := v.Must(v.NewVersion("8.4.10"))
	md220 := v.Must(v.NewVersion("2.2.0"))
	md240 := v.Must(v.NewVersion("2.4.0"))

	if !metadataTooOldForShell(shell2610, md220) {
		t.Fatal("mysqlsh 26.10 should reject metadata 2.2.0")
	}
	if metadataTooOldForShell(shell2610, md240) {
		t.Fatal("mysqlsh 26.10 should accept metadata 2.4.0")
	}
	if metadataTooOldForShell(shell84, md220) {
		t.Fatal("mysqlsh 8.4 should still accept metadata 2.2.0")
	}
	if metadataTooOldForShell(shell2610, nil) {
		t.Fatal("missing metadata is not an old schema")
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

func TestIsLowestOrdinal(t *testing.T) {
	t.Parallel()

	peers := sets.New[string](
		"gr-big-data-mysql-0.gr-big-data-mysql.ns",
		"gr-big-data-mysql-1.gr-big-data-mysql.ns",
		"gr-big-data-mysql-2.gr-big-data-mysql.ns",
	)
	if !isLowestOrdinal("gr-big-data-mysql-0.gr-big-data-mysql.ns", peers) {
		t.Fatal("mysql-0 should create the restored cluster")
	}
	if isLowestOrdinal("gr-big-data-mysql-1.gr-big-data-mysql.ns", peers) {
		t.Fatal("mysql-1 should wait for mysql-0")
	}
	if isLowestOrdinal("not-a-pod", peers) {
		t.Fatal("unparseable host must not create a cluster")
	}
}

func TestShouldDropForeignMetadata(t *testing.T) {
	t.Parallel()

	if !shouldDropForeignMetadata(false, true) {
		t.Fatal("lowest ordinal should drop donor metadata when no other peer has a cluster")
	}
	if shouldDropForeignMetadata(true, true) {
		t.Fatal("must not drop metadata cloned from a peer that already has a cluster")
	}
	if shouldDropForeignMetadata(false, false) {
		t.Fatal("a higher ordinal must wait instead of dropping metadata")
	}
}
