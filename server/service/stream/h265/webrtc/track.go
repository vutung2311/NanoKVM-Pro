package webrtc

import (
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4/pkg/media"
	log "github.com/sirupsen/logrus"
)

func (t *Track) updateExtension() {
	t.extensions.InitPlayoutDelay()
}

func (t *Track) packetizeVideo(sample media.Sample, keyframe bool, width, height uint16) ([]*rtp.Packet, error) {
	return t.extensions.PacketizeVideo(t.videoPacketizer, sample, keyframe, width, height)
}

func (t *Track) writeVideoSample(sample media.Sample, keyframe bool, width, height uint16) error {
	return t.extensions.WriteVideoSample(t.video, t.videoPacketizer, sample, keyframe, width, height)
}

func (t *Track) writeVideo(sample media.Sample, keyframe bool, width, height uint16) {
	err := t.writeVideoSample(sample, keyframe, width, height)
	if err != nil {
		log.Errorf("failed to write h265 video: %s", err)
	}
}

func (t *Track) writeAudio(sample media.Sample) {
	err := t.audio.WriteSample(sample)
	if err != nil {
		log.Errorf("failed to send h265 audio: %s", err)
	}
}
