package gr

import (
	"testing"

	v "github.com/hashicorp/go-version"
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
