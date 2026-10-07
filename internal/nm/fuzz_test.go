package nm

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func FuzzJSONFrameRecovery(f *testing.F) {
	for _, body := range []string{`{"cmd":"status"}`, `{"cmd":`, `null`, `[]`, `{"cmd":"init","profileID":"../../state"}`, `{"cmd":"logout","unknown":"field"}`, "\x00\xff"} {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > 4096 {
			t.Skip()
		}
		var input bytes.Buffer
		var header [4]byte
		binary.LittleEndian.PutUint32(header[:], uint32(len(body)))
		input.Write(header[:])
		input.Write(body)
		input.Write(frame(t, `{"cmd":"status"}`))
		codec := NewCodec(&input, nil)
		first, err := codec.Read()
		if err == nil && first == nil {
			t.Fatal("a successful decode returned a nil request")
		}
		second, err := codec.Read()
		if err != nil || second == nil || second.Cmd != CmdStatus {
			t.Fatal("an untrusted JSON body desynchronized the next native message")
		}
	})
}
