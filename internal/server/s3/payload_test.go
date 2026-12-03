package s3

import (
	"encoding/binary"
	"testing"
)

func TestCRC64NVME(t *testing.T) {
	h := checksumHash("crc64nvme")
	h.Write([]byte("123456789"))
	if got := binary.BigEndian.Uint64(h.Sum(nil)); got != 0xae8b14860a799888 {
		t.Fatalf("crc64nvme = %x", got)
	}
}

func TestURIEncode(t *testing.T) {
	if got := uriEncode("/backups/a b+c~ü.txt", false); got != "/backups/a%20b%2Bc~%C3%BC.txt" {
		t.Fatal(got)
	}
	if got := uriEncode("a/b", true); got != "a%2Fb" {
		t.Fatal(got)
	}
}

func TestObjectRel(t *testing.T) {
	for key, ok := range map[string]bool{
		"a.txt": true, "dir/sub/x.bin": true, "dir/": true,
		"/abs": false, "a//b": false, "../x": false, "a/./b": false, "a/../b": false, ".homelydrive-trash/x": false,
	} {
		if _, got := objectRel("bucket", key); got != ok {
			t.Errorf("%q: %v", key, got)
		}
	}
}
