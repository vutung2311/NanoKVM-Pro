package stream

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	log "github.com/sirupsen/logrus"
)

const (
	// PlayoutDelayExtensionURI identifies the WebRTC RTP playout-delay header extension.
	PlayoutDelayExtensionURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"
	// ColorSpaceExtensionURI identifies the WebRTC RTP color-space header extension.
	ColorSpaceExtensionURI = "http://www.webrtc.org/experiments/rtp-hdrext/color-space"
)

var (
	vencFullRange     bool
	vencFullRangeOnce sync.Once
)

// VencFullRange reports whether KVM_VENC_FULL_RANGE=1 is set for the encoder VUI shim.
func VencFullRange() bool {
	vencFullRangeOnce.Do(func() {
		vencFullRange = os.Getenv("KVM_VENC_FULL_RANGE") == "1"
	})
	return vencFullRange
}

// ColorSpacePayload builds the 4-byte non-HDR payload for WebRTC's
// http://www.webrtc.org/experiments/rtp-hdrext/color-space RTP header extension.
// Primaries and matrix match VENC SPS VUI (BT.709 for HD+/unspecified, BT.601 for SD),
// while transfer is IEC 61966-2-1 sRGB (13) so hardware overlays and Skia match.
func ColorSpacePayload(width, height uint16, fullRange bool) [4]byte {
	primaries := uint8(6)
	matrix := uint8(6)
	if (width == 0 && height == 0) || width >= 1280 || height >= 720 {
		primaries = 1
		matrix = 1
	}

	const transferSRGB = uint8(13)
	rangeID := uint8(1) // webrtc::ColorSpace::RangeID::kLimited
	if fullRange {
		rangeID = 2 // webrtc::ColorSpace::RangeID::kFull
	}

	return [4]byte{primaries, transferSRGB, matrix, rangeID << 4}
}

// IsKeyframeRequestRTCP reports whether raw contains an RTCP PLI or FIR feedback packet.
func IsKeyframeRequestRTCP(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	pkts, err := rtcp.Unmarshal(raw)
	if err != nil {
		return false
	}
	for _, pkt := range pkts {
		switch pkt.(type) {
		case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
			return true
		}
	}
	return false
}

// StartRTCPReader drains RTCP packets from sender and invokes onKeyframeRequest
// whenever the peer sends a PLI or FIR packet.
func StartRTCPReader(sender *webrtc.RTPSender, onKeyframeRequest func()) {
	rtcpBuf := make([]byte, 1500)
	for {
		n, _, err := sender.Read(rtcpBuf)
		if err != nil {
			log.Debugf("RTCP reader error: %v", err)
			return
		}
		if onKeyframeRequest != nil && IsKeyframeRequestRTCP(rtcpBuf[:n]) {
			onKeyframeRequest()
		}
	}
}

// NegotiateVideoHeaderExtensions resolves the negotiated 1-byte RTP header
// extension IDs (1..14) for playout-delay and color-space from pc's video sender,
// falling back to its video receiver when needed.
func NegotiateVideoHeaderExtensions(pc *webrtc.PeerConnection) (playoutDelayID, colorSpaceID uint8, err error) {
	var exts []webrtc.RTPHeaderExtensionParameter
	senders := pc.GetSenders()
	if len(senders) > 0 {
		exts = senders[0].GetParameters().HeaderExtensions
	}
	receivers := pc.GetReceivers()
	if len(exts) == 0 && len(receivers) > 0 {
		exts = receivers[0].GetParameters().HeaderExtensions
	}
	if len(senders) == 0 && len(receivers) == 0 {
		return 0, 0, errors.New("no RTP sender or receiver found for video")
	}

	for _, ext := range exts {
		if ext.ID < 1 || ext.ID > 14 {
			continue
		}
		switch ext.URI {
		case PlayoutDelayExtensionURI:
			playoutDelayID = uint8(ext.ID)
		case ColorSpaceExtensionURI:
			colorSpaceID = uint8(ext.ID)
		}
	}
	return playoutDelayID, colorSpaceID, nil
}

// VideoTrackExtensions tracks per-track negotiated RTP header extension IDs and
// the last color-space extension value sent for a video stream.
type VideoTrackExtensions struct {
	PlayoutDelayID            atomic.Uint32
	PlayoutDelayExtensionData []byte
	ColorSpaceID              atomic.Uint32

	mu             sync.Mutex
	lastColorSpace [4]byte
	hasColorSpace  bool
}

// ApplyNegotiated resolves negotiated header extension IDs on pc and stores them atomically.
func (e *VideoTrackExtensions) ApplyNegotiated(pc *webrtc.PeerConnection) error {
	playoutID, colorID, err := NegotiateVideoHeaderExtensions(pc)
	if err != nil {
		return err
	}
	if playoutID != 0 {
		e.PlayoutDelayID.Store(uint32(playoutID))
		log.Debugf("found and set playout delay extension ID to: %d", playoutID)
	} else {
		log.Warnf("playout-delay header extension not negotiated")
	}
	if colorID != 0 {
		e.ColorSpaceID.Store(uint32(colorID))
		log.Debugf("found and set color space extension ID to: %d", colorID)
	} else {
		log.Warnf("color-space header extension not negotiated")
	}
	return nil
}

// InitPlayoutDelay prepares the zero-delay playout-delay extension payload once.
func (e *VideoTrackExtensions) InitPlayoutDelay() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.PlayoutDelayExtensionData) > 0 {
		return
	}
	playoutDelay := &rtp.PlayoutDelayExtension{
		MinDelay: 0,
		MaxDelay: 0,
	}
	if data, err := playoutDelay.Marshal(); err == nil {
		e.PlayoutDelayExtensionData = data
	}
}

// PacketizeVideo packetizes sample and attaches negotiated playout-delay and
// color-space RTP header extensions.
func (e *VideoTrackExtensions) PacketizeVideo(packetizer rtp.Packetizer, sample media.Sample, keyframe bool, width, height uint16) ([]*rtp.Packet, error) {
	samples := uint32(sample.Duration.Seconds() * 90000)
	packets := packetizer.Packetize(sample.Data, samples)

	playoutID := uint8(e.PlayoutDelayID.Load())
	colorID := uint8(e.ColorSpaceID.Load())
	cs := ColorSpacePayload(width, height, VencFullRange())

	e.mu.Lock()
	playoutData := e.PlayoutDelayExtensionData
	sendCS := colorID >= 1 && colorID <= 14 && (keyframe || !e.hasColorSpace || cs != e.lastColorSpace)
	e.mu.Unlock()

	for i, p := range packets {
		if playoutID >= 1 && playoutID <= 14 && len(playoutData) > 0 {
			p.Header.Extension = true
			p.Header.ExtensionProfile = 0xBEDE
			if err := p.Header.SetExtension(playoutID, playoutData); err != nil {
				return nil, err
			}
		}
		if sendCS && i == len(packets)-1 {
			p.Header.Extension = true
			p.Header.ExtensionProfile = 0xBEDE
			if err := p.Header.SetExtension(colorID, cs[:]); err != nil {
				return nil, err
			}
		}
	}

	if sendCS && len(packets) > 0 {
		e.mu.Lock()
		e.lastColorSpace = cs
		e.hasColorSpace = true
		e.mu.Unlock()
	}

	return packets, nil
}

// WriteVideoSample packetizes sample with negotiated extensions and writes each
// resulting RTP packet to track.
func (e *VideoTrackExtensions) WriteVideoSample(track *webrtc.TrackLocalStaticRTP, packetizer rtp.Packetizer, sample media.Sample, keyframe bool, width, height uint16) error {
	packets, err := e.PacketizeVideo(packetizer, sample, keyframe, width, height)
	if err != nil {
		log.Errorf("Failed to set extension: %v", err)
		return err
	}

	for _, p := range packets {
		if err := track.WriteRTP(p); err != nil {
			log.Errorf("failed to write RTP: %v", err)
			return err
		}
	}

	return nil
}
