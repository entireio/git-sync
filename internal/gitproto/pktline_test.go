package gitproto

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"

	"entire.io/entire/git-sync/internal/useragent"
)

func TestPacketReaderHandlesSpecialPackets(t *testing.T) {
	reader := NewPacketReader(bytes.NewBufferString("0000000100020006a\n"))

	kind, payload, err := reader.ReadPacket()
	if err != nil {
		t.Fatalf("read flush: %v", err)
	}
	if kind != PacketFlush || payload != nil {
		t.Fatalf("unexpected flush: kind=%v payload=%q", kind, payload)
	}

	kind, _, err = reader.ReadPacket()
	if err != nil {
		t.Fatalf("read delim: %v", err)
	}
	if kind != PacketDelim {
		t.Fatalf("unexpected delim kind: %v", kind)
	}

	kind, _, err = reader.ReadPacket()
	if err != nil {
		t.Fatalf("read response-end: %v", err)
	}
	if kind != PacketResponseEnd {
		t.Fatalf("unexpected response-end kind: %v", kind)
	}

	kind, payload, err = reader.ReadPacket()
	if err != nil {
		t.Fatalf("read data: %v", err)
	}
	if kind != PacketData || string(payload) != "a\n" {
		t.Fatalf("unexpected data: kind=%v payload=%q", kind, payload)
	}
}

func TestPacketReaderHandlesEmptyDataPacket(t *testing.T) {
	reader := NewPacketReader(bytes.NewBufferString("0004"))

	kind, payload, err := reader.ReadPacket()
	if err != nil {
		t.Fatalf("read empty data packet: %v", err)
	}
	if kind != PacketData {
		t.Fatalf("kind = %v, want PacketData", kind)
	}
	if len(payload) != 0 {
		t.Fatalf("payload length = %d, want 0", len(payload))
	}
}

func TestDecodeV2Capabilities(t *testing.T) {
	wire := "" +
		"000eversion 2\n" +
		"0013ls-refs=unborn\n" +
		"0012fetch=shallow\n" +
		"0013agent=git/test\n" +
		"0000"
	caps, err := DecodeV2Capabilities(bytes.NewBufferString(wire))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !caps.Supports("ls-refs") {
		t.Fatalf("expected ls-refs capability")
	}
	if got := caps.Value("fetch"); got != "shallow" {
		t.Fatalf("unexpected fetch value %q", got)
	}
	if got := caps.Value("agent"); got != "git/test" {
		t.Fatalf("unexpected agent value %q", got)
	}
}

func TestPacketReaderMalformedLength(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "non-hex characters",
			input: "xxxx",
		},
		{
			name:  "partial hex with invalid char",
			input: "00gz",
		},
		{
			name:  "uppercase non-hex",
			input: "ZZZZ",
		},
		{
			name:  "length exceeds pkt-line max",
			input: "fff1",
		},
		{
			name:  "largest 16-bit length exceeds pkt-line max",
			input: "ffff",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := NewPacketReader(bytes.NewBufferString(tt.input))
			_, _, err := reader.ReadPacket()
			if err == nil {
				t.Fatal("expected error for malformed hex length, got nil")
			}
			if !errors.Is(err, pktline.ErrInvalidPktLen) {
				t.Fatalf("error = %v, want %v", err, pktline.ErrInvalidPktLen)
			}
		})
	}
}

func TestPacketReaderAcceptsMaxLengthPacket(t *testing.T) {
	reader := NewPacketReader(bytes.NewBufferString("fff0" + strings.Repeat("a", pktline.MaxPayloadSize)))

	kind, payload, err := reader.ReadPacket()
	if err != nil {
		t.Fatalf("read max length packet: %v", err)
	}
	if kind != PacketData {
		t.Fatalf("kind = %v, want PacketData", kind)
	}
	if len(payload) != pktline.MaxPayloadSize {
		t.Fatalf("payload length = %d, want %d", len(payload), pktline.MaxPayloadSize)
	}
}

func TestPacketReaderTruncatedPayload(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "header claims 10 bytes total but payload is short",
			input: "000aab",
		},
		{
			name:  "header claims 8 bytes total but only 1 byte of payload",
			input: "0008x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := NewPacketReader(bytes.NewBufferString(tt.input))
			_, _, err := reader.ReadPacket()
			if err == nil {
				t.Fatal("expected error for truncated payload, got nil")
			}
		})
	}
}

func TestDecodeV2CapabilitiesMissingVersion(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "wrong version string",
			input: "000eversion 1\n" + "0000",
		},
		{
			name:  "no version line at all, just capabilities",
			input: "0013ls-refs=unborn\n" + "0000",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeV2Capabilities(bytes.NewBufferString(tt.input))
			if err == nil {
				t.Fatal("expected error for missing version 2 line, got nil")
			}
		})
	}
}

func TestDecodeV2CapabilitiesEmptyFlush(t *testing.T) {
	// Flush packet (0000) before the version line should be skipped,
	// but if the stream is only flushes with no version line, it should error.
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{
			name:    "flush before version line is skipped",
			input:   "0000" + "000eversion 2\n" + "0013ls-refs=unborn\n" + "0000",
			wantErr: false,
		},
		{
			name:    "only flush packets with no data causes EOF",
			input:   "0000",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps, err := DecodeV2Capabilities(bytes.NewBufferString(tt.input))
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !caps.Supports("ls-refs") {
				t.Fatal("expected ls-refs capability after flush-then-version")
			}
		})
	}
}

func TestEncodeV2Command(t *testing.T) {
	t.Parallel()
	caps := &V2Capabilities{Caps: map[string]string{"agent": "git/test", "object-format": "sha256"}}
	args := &packp.FetchArgs{
		Wants:      []plumbing.Hash{plumbing.NewHash(strings.Repeat("2", 40)), plumbing.NewHash(strings.Repeat("1", 40))},
		Haves:      []plumbing.Hash{plumbing.NewHash(strings.Repeat("3", 40))},
		Done:       true,
		NoProgress: true,
		OFSDelta:   true,
	}
	req, err := encodeV2Command("fetch", caps, args)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	want := FormatPktLine("command=fetch\n") +
		FormatPktLine("agent="+useragent.GoGit()+"\n") +
		FormatPktLine("object-format=sha256\n") +
		"0001" +
		FormatPktLine("no-progress\n") +
		FormatPktLine("ofs-delta\n") +
		FormatPktLine("want "+strings.Repeat("2", 40)+"\n") +
		FormatPktLine("want "+strings.Repeat("1", 40)+"\n") +
		FormatPktLine("have "+strings.Repeat("3", 40)+"\n") +
		FormatPktLine("done\n") +
		"0000"
	if string(req) != want {
		t.Fatalf("unexpected request:\ngot:  %q\nwant: %q", req, want)
	}
}

func TestPacketReaderEOF(t *testing.T) {
	// Reading from an empty reader should return io.EOF.
	reader := NewPacketReader(bytes.NewReader(nil))
	_, _, err := reader.ReadPacket()
	if err == nil {
		t.Fatal("expected error from empty reader, got nil")
	}
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected io.EOF or io.ErrUnexpectedEOF, got %v", err)
	}
}

func TestFormatPktLine(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "a\n", want: "0006a\n"},
		{input: "hello\n", want: "000ahello\n"},
		{input: "", want: "0004"},
		{input: "version 2\n", want: "000eversion 2\n"},
	}
	for _, tt := range tests {
		got := FormatPktLine(tt.input)
		if got != tt.want {
			t.Errorf("FormatPktLine(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestNewPacketReaderWithBufioReader(t *testing.T) {
	// When passed a *bufio.Reader, NewPacketReader should reuse it instead
	// of wrapping it again.
	input := bytes.NewBufferString("0000")
	br := bufio.NewReader(input)
	pr := NewPacketReader(br)
	if pr.BufReader() != br {
		t.Error("expected NewPacketReader to reuse the provided *bufio.Reader")
	}
	kind, _, err := pr.ReadPacket()
	if err != nil {
		t.Fatalf("ReadPacket error: %v", err)
	}
	if kind != PacketFlush {
		t.Errorf("expected PacketFlush, got %v", kind)
	}
}

func TestParseHexLengthUppercase(t *testing.T) {
	// Uppercase hex should also parse correctly (hexVal covers A-F).
	// 0x000A = 10 total, payload = 10 - 4 = 6 bytes.
	wire := "000AABCDEF"
	pr := NewPacketReader(bytes.NewBufferString(wire))
	kind, payload, err := pr.ReadPacket()
	if err != nil {
		t.Fatalf("ReadPacket error: %v", err)
	}
	if kind != PacketData {
		t.Fatalf("expected PacketData, got %v", kind)
	}
	if string(payload) != "ABCDEF" {
		t.Errorf("payload = %q, want %q", payload, "ABCDEF")
	}
}
