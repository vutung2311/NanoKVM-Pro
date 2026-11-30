package webrtc

import (
	"io"
	"os/exec"
	"sync"
	"sync/atomic"

	"NanoKVM-Server/service/stream"
	"NanoKVM-Server/service/stream/opus"
	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type WebRTCManager struct {
	clients        map[*websocket.Conn]*Client
	clientSnapshot atomic.Pointer[[]*Client]
	videoSending   int32
	audioSending   int32
	videoStatus    int32
	mutex          sync.Mutex
}

type Client struct {
	ws    *websocket.Conn
	video *webrtc.PeerConnection
	audio *webrtc.PeerConnection
	track *Track
	mutex sync.Mutex
}

type SignalingHandler struct {
	client *Client
}

type Track struct {
	extensions      stream.VideoTrackExtensions
	videoPacketizer rtp.Packetizer
	video           *webrtc.TrackLocalStaticRTP
	audio           *webrtc.TrackLocalStaticSample
}

type AudioInputPlayer struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	mutex   sync.Mutex
	active  bool
	decoder *opus.Decoder
}

type Message struct {
	Event string `json:"event"`
	Data  string `json:"data"`
}
