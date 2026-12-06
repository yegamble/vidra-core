package ipfsreference

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// The API may not import the enroller (kubo/boundary_test.go), so this reads
// enroll.go's source: PermanentRefusalCodes must be exactly the list the
// enroller retries on its permanent-refusal delay.
func TestPermanentRefusalCodesMatchTheEnroller(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("enroll", "enroll.go"))
	if err != nil {
		t.Fatal(err)
	}
	list := regexp.MustCompile(`(?s)var permanentCodes = \[\]string\{(.*?)\}`).FindSubmatch(src)
	if list == nil {
		t.Fatal("enroll.go no longer declares permanentCodes")
	}
	values := map[string]string{}
	for _, m := range regexp.MustCompile(`(Code\w+)\s*=\s*"([^"]+)"`).FindAllSubmatch(src, -1) {
		values[string(m[1])] = string(m[2])
	}
	var want []string
	for _, name := range regexp.MustCompile(`Code\w+`).FindAll(list[1], -1) {
		want = append(want, values[string(name)])
	}
	if got := PermanentRefusalCodes(); len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("PermanentRefusalCodes() = %v, enroll.go retries %v as permanent", got, want)
	}
}
