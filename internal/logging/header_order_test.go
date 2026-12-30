package logging

import (
	"bytes"
	"strings"
	"testing"
)

func TestRequestLogStableHeaderOrder(t *testing.T) {
	headers := map[string][]string{"Z-Test": {"2", "1"}, "A-Test": {"3"}, "Authorization": {"Bearer secret-long-synthetic-value"}}
	for i := 0; i < 12; i++ {
		var buf bytes.Buffer
		if err := writeResponseSection(&buf, 200, true, headers, nil, nil, true); err != nil {
			t.Fatal(err)
		}
		seen := buf.String()
		if !strings.Contains(seen, "A-Test: 3\nAuthorization: ") || !strings.Contains(seen, "Z-Test: 2\nZ-Test: 1\n") || strings.Index(seen, "A-Test:") > strings.Index(seen, "Z-Test:") || strings.Contains(seen, "secret-long-synthetic-value") {
			t.Fatal("header order or redaction violated")
		}
	}
}
