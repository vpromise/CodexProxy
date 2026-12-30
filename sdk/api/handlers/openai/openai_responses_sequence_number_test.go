package openai

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/tidwall/gjson"
)

func TestResponsesFilteredSequence(t *testing.T) {
	for _, tc := range []struct{ name, terminal string }{
		{"completed", `{"type":"response.completed","sequence_number":5,"response":{"output":[]}}`},
		{"incomplete", `{"type":"response.incomplete","sequence_number":5,"response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`},
		{"failed", `{"type":"response.failed","sequence_number":5,"response":{"error":{"message":"failed"}}}`},
		{"error", `{"type":"error","sequence_number":5,"message":"failed"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f responsesSSEFramer
			var out bytes.Buffer
			for _, chunk := range []string{
				"data: " + `{"type":"response.created","sequence_number":0}` + "\n\n",
				"event: response.metadata\ndata: " + `{"sequence_number":1}` + "\n\n",
				"data: " + `{"type":"responsesapi.private"}` + "\n\n",
				"data: " + `{"type":"codex.rate_limits","sequence_number":2}` + "\n\n",
				"id: keep-me\nevent: response.output_item.done\ndata: " + `{"type":"response.output_item.done","sequence_`,
				`number":3,"output_index":0,"item":{"type":"message","id":"m1"}}` + "\n\n",
				"data: " + `{"type":"response.output_text.delta","sequence_number":4,"delta":"a"}` + "\n\n",
				"data: " + tc.terminal + "\n\n",
			} {
				f.WriteChunk(&out, []byte(chunk))
			}
			f.Flush(&out)
			if !strings.Contains(out.String(), "id: keep-me") {
				t.Fatal(out.String())
			}
			var count int
			for line := range strings.SplitSeq(out.String(), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				payload := strings.TrimPrefix(line, "data: ")
				if seq := gjson.Get(payload, "sequence_number"); seq.Type != gjson.Number || seq.Int() != int64(count) {
					t.Fatalf("want %d: %s", count, payload)
				}
				if count == 3 && tc.name == "completed" && gjson.Get(payload, "response.output.0.id").String() != "m1" {
					t.Fatal(payload)
				}
				count++
			}
			if count != 4 {
				t.Fatal(out.String())
			}
		})
	}
}

func TestResponsesPreservesSequenceWithoutProvenGap(t *testing.T) {
	for _, seq := range []string{"null", "-1", "3.4", `"1"`, "9223372036854775808", "0"} {
		var f responsesSSEFramer
		f.repairFrame([]byte(`data: {"type":"response.created","sequence_number":0}`))
		f.repairFrame([]byte(`data: {"type":"response.metadata","sequence_number":` + seq + `}`))
		original := []byte(`data: {"type":"response.output_text.delta","sequence_number":1}`)
		if got := f.repairFrame(original); !bytes.Equal(got, original) {
			t.Fatalf("drop %s changed %s", seq, got)
		}
	}
	for _, native := range []bool{false, true} {
		f := responsesSSEFramer{isCodexClient: native}
		f.repairFrame([]byte(`data: {"type":"response.created","sequence_number":0}`))
		f.repairFrame([]byte(`data: {"type":"responsesapi.private","sequence_number":1}`))
		if native {
			extra := `data: {"type":"response.output_text.delta","sequence_number":2}`
			if got := f.repairFrame([]byte(extra)); string(got) != extra {
				t.Fatal(string(got))
			}
		}
		for _, frame := range []string{
			`data: {"type":"response.output_text.delta"}`,
			`data: {"type":"response.output_text.delta","sequence_number":1.5}`,
			`data: {"type":"response.output_text.delta","sequence_number":9223372036854775808}`,
			`data: {"type":"response.created","sequence_number":7}`,
			`data: {"type":"response.output_text.delta","sequence_number":8}`,
		} {
			if got := f.repairFrame([]byte(frame)); string(got) != frame {
				t.Fatal(string(got))
			}
		}
	}
}

func TestForwardResponsesStream_RenumbersTerminalErrorAfterFilteredMetadata(t *testing.T) {
	h, recorder, c, flusher := newResponsesStreamTestHandler(t)

	data := make(chan []byte)
	errs := make(chan *interfaces.ErrorMessage, 1)
	go func() {
		data <- []byte("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n")
		data <- []byte("event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"sequence_number\":1}\n\n")
		data <- []byte("event: response.metadata\ndata: {\"type\":\"response.metadata\",\"sequence_number\":2,\"metadata\":{}}\n\n")
		// Unbuffered send guarantees the consumer processed the preceding metadata frame before reading errs.
		data <- []byte{}
		errs <- &interfaces.ErrorMessage{
			StatusCode: http.StatusBadGateway,
			Error:      errors.New(`{"error":{"type":"server_error","code":"server_error","message":"upstream failed"},"sequence_number":3}`),
		}
		close(errs)
		close(data)
	}()

	h.forwardResponsesStream(c, flusher, func(error) {}, data, errs, nil)

	body := recorder.Body.String()
	if !strings.Contains(body, `"sequence_number":2`) || !strings.Contains(body, "event: error") || strings.Contains(body, "response.metadata") || strings.Contains(body, `"sequence_number":3`) {
		t.Fatal(body)
	}
}
