package stream

import (
	"testing"

	"github.com/pion/rtcp"
)

func TestColorSpacePayload(t *testing.T) {
	cases := []struct {
		name      string
		width     uint16
		height    uint16
		fullRange bool
		want      [4]byte
	}{
		{name: "1080p limited", width: 1920, height: 1080, fullRange: false, want: [4]byte{1, 13, 1, 0x10}},
		{name: "1080p full", width: 1920, height: 1080, fullRange: true, want: [4]byte{1, 13, 1, 0x20}},
		{name: "1024x768 limited", width: 1024, height: 768, fullRange: false, want: [4]byte{1, 13, 1, 0x10}},
		{name: "800x600 limited", width: 800, height: 600, fullRange: false, want: [4]byte{6, 13, 6, 0x10}},
		{name: "800x600 full", width: 800, height: 600, fullRange: true, want: [4]byte{6, 13, 6, 0x20}},
		{name: "0x0 limited", width: 0, height: 0, fullRange: false, want: [4]byte{1, 13, 1, 0x10}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ColorSpacePayload(tc.width, tc.height, tc.fullRange)
			if got != tc.want {
				t.Fatalf("ColorSpacePayload(%d, %d, %v) = %v, want %v", tc.width, tc.height, tc.fullRange, got, tc.want)
			}
		})
	}
}

func TestIsKeyframeRequestRTCP(t *testing.T) {
	pliRaw, err := (rtcp.PictureLossIndication{SenderSSRC: 1, MediaSSRC: 2}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !IsKeyframeRequestRTCP(pliRaw) {
		t.Fatal("expected PictureLossIndication to return true")
	}

	firRaw, err := (rtcp.FullIntraRequest{
		SenderSSRC: 1,
		MediaSSRC:  2,
		FIR:        []rtcp.FIREntry{{SSRC: 2, SequenceNumber: 1}},
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !IsKeyframeRequestRTCP(firRaw) {
		t.Fatal("expected FullIntraRequest to return true")
	}

	rrRaw, err := (rtcp.ReceiverReport{SSRC: 1}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if IsKeyframeRequestRTCP(rrRaw) {
		t.Fatal("expected ReceiverReport to return false")
	}

	if IsKeyframeRequestRTCP(nil) {
		t.Fatal("expected nil bytes to return false")
	}
	if IsKeyframeRequestRTCP([]byte{0x01, 0x02}) {
		t.Fatal("expected invalid RTCP bytes to return false")
	}
}
