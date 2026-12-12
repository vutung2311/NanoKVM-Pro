package webrtc

import (
	"bytes"
	"testing"
	"time"

	"NanoKVM-Server/service/stream"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

func TestH265HeaderExtensionsAndRTCPFeedback(t *testing.T) {
	answerME, err := createMediaEngine()
	if err != nil {
		t.Fatal(err)
	}
	answerer, err := createPeerConnection(nil, answerME)
	if err != nil {
		t.Fatal(err)
	}
	defer answerer.Close()

	offerME, err := createMediaEngine()
	if err != nil {
		t.Fatal(err)
	}
	offerer, err := createPeerConnection(nil, offerME)
	if err != nil {
		t.Fatal(err)
	}
	defer offerer.Close()

	if _, err := offerer.AddTransceiverFromKind(
		webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly},
	); err != nil {
		t.Fatal(err)
	}

	track, err := webrtc.NewTrackLocalStaticRTP(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000},
		"video",
		"pion-video",
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := answerer.AddTrack(track); err != nil {
		t.Fatal(err)
	}

	offer, err := offerer.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := offerer.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	if err := answerer.SetRemoteDescription(offer); err != nil {
		t.Fatal(err)
	}
	answer, err := answerer.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := answerer.SetLocalDescription(answer); err != nil {
		t.Fatal(err)
	}

	senders := answerer.GetSenders()
	if len(senders) == 0 {
		t.Fatal("expected at least one video sender on answerer")
	}

	params := senders[0].GetParameters()
	var playoutID, colorID int
	for _, ext := range params.HeaderExtensions {
		switch ext.URI {
		case stream.PlayoutDelayExtensionURI:
			playoutID = ext.ID
		case stream.ColorSpaceExtensionURI:
			colorID = ext.ID
		}
	}
	if playoutID < 1 || playoutID > 14 {
		t.Fatalf("unexpected playout-delay header extension ID: %d (exts=%+v)", playoutID, params.HeaderExtensions)
	}
	if colorID < 1 || colorID > 14 {
		t.Fatalf("unexpected color-space header extension ID: %d (exts=%+v)", colorID, params.HeaderExtensions)
	}

	gotPlayout, gotColor, err := stream.NegotiateVideoHeaderExtensions(answerer)
	if err != nil {
		t.Fatal(err)
	}
	if int(gotPlayout) != playoutID || int(gotColor) != colorID {
		t.Fatalf("NegotiateVideoHeaderExtensions = (%d, %d), want (%d, %d)", gotPlayout, gotColor, playoutID, colorID)
	}

	var hasPLI, hasFIR bool
	for _, codec := range params.Codecs {
		if codec.MimeType == webrtc.MimeTypeH265 {
			for _, fb := range codec.RTCPFeedback {
				if fb.Type == "nack" && fb.Parameter == "pli" {
					hasPLI = true
				}
				if fb.Type == "ccm" && fb.Parameter == "fir" {
					hasFIR = true
				}
			}
		}
	}
	if !hasPLI || !hasFIR {
		t.Fatalf("expected H265 RTCPFeedback to include pli and fir (hasPLI=%v, hasFIR=%v, codecs=%+v)", hasPLI, hasFIR, params.Codecs)
	}
}

func TestH265TrackPacketizeColorSpace(t *testing.T) {
	packetizer := rtp.NewPacketizer(
		1200,
		100,
		0x1234ABCD,
		&codecs.H265Payloader{},
		rtp.NewFixedSequencer(1),
		90000,
	)

	tr := &Track{
		videoPacketizer: packetizer,
	}
	tr.updateExtension()
	tr.extensions.PlayoutDelayID.Store(2)
	tr.extensions.ColorSpaceID.Store(3)

	// Multi-packet keyframe NALU (> MTU) so only the final packet carries color-space.
	idrSampleData := append([]byte{0x00, 0x00, 0x00, 0x01, 0x26, 0x01}, bytes.Repeat([]byte{0xaa}, 1500)...)
	deltaSampleData := append([]byte{0x00, 0x00, 0x00, 0x01, 0x02, 0x01}, bytes.Repeat([]byte{0xbb}, 200)...)

	keyPkts, err := tr.packetizeVideo(media.Sample{Data: idrSampleData, Duration: 16 * time.Millisecond}, true, 1920, 1080)
	if err != nil {
		t.Fatal(err)
	}
	if len(keyPkts) < 2 {
		t.Fatalf("expected >= 2 RTP packets for keyframe, got %d", len(keyPkts))
	}
	for i, p := range keyPkts {
		if got := p.Header.GetExtension(2); len(got) == 0 {
			t.Fatalf("keyframe packet %d missing playout-delay extension", i)
		}
		cs := p.Header.GetExtension(3)
		if i < len(keyPkts)-1 {
			if len(cs) != 0 {
				t.Fatalf("non-final keyframe packet %d unexpectedly carried color-space extension: %v", i, cs)
			}
		} else {
			if !p.Header.Marker {
				t.Fatal("expected final keyframe packet to have Marker=true")
			}
			want := []byte{1, 13, 1, 0x10}
			if !bytes.Equal(cs, want) {
				t.Fatalf("final keyframe packet color-space = %v, want %v", cs, want)
			}
		}
	}

	// Delta frame at the same 1920x1080 resolution omits color-space.
	deltaPkts, err := tr.packetizeVideo(media.Sample{Data: deltaSampleData, Duration: 16 * time.Millisecond}, false, 1920, 1080)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range deltaPkts {
		if cs := p.Header.GetExtension(3); len(cs) != 0 {
			t.Fatalf("delta packet %d at unchanged resolution unexpectedly carried color-space: %v", i, cs)
		}
	}

	// Delta frame after resolution change to 800x600 re-attaches SD BT.601 + sRGB color-space.
	sdPkts, err := tr.packetizeVideo(media.Sample{Data: deltaSampleData, Duration: 16 * time.Millisecond}, false, 800, 600)
	if err != nil {
		t.Fatal(err)
	}
	if len(sdPkts) == 0 {
		t.Fatal("expected at least 1 RTP packet after resolution change")
	}
	lastSD := sdPkts[len(sdPkts)-1]
	if !lastSD.Header.Marker {
		t.Fatal("expected final packet after resolution change to have Marker=true")
	}
	wantSD := []byte{6, 13, 6, 0x10}
	if got := lastSD.Header.GetExtension(3); !bytes.Equal(got, wantSD) {
		t.Fatalf("resolution change color-space = %v, want %v", got, wantSD)
	}
}
