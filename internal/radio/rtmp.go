package radio

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

const rtmpVersion = 0x03

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

type muxListener struct {
	net.Listener
	httpConns chan net.Conn
	onRTMP    func(net.Conn)
}

// WrapListener multiplexes RTMP (first byte 0x03) and HTTP on a single TCP listener.
func WrapListener(base net.Listener, onRTMP func(net.Conn)) net.Listener {
	ml := &muxListener{
		Listener:  base,
		httpConns: make(chan net.Conn, 128),
		onRTMP:    onRTMP,
	}
	go ml.acceptLoop()
	return ml
}

func (ml *muxListener) acceptLoop() {
	for {
		conn, err := ml.Listener.Accept()
		if err != nil {
			close(ml.httpConns)
			return
		}
		go ml.dispatch(conn)
	}
}

func (ml *muxListener) dispatch(conn net.Conn) {
	br := bufio.NewReaderSize(conn, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	first, err := br.Peek(1)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return
	}
	wrapped := &peekedConn{Conn: conn, r: br}
	if first[0] == rtmpVersion {
		go ml.onRTMP(wrapped)
		return
	}
	ml.httpConns <- wrapped
}

func (ml *muxListener) Accept() (net.Conn, error) {
	conn, ok := <-ml.httpConns
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

// HandleRTMPConn processes an incoming RTMP publish connection and pipes its audio into a manual station.
func (m *Manager) HandleRTMPConn(conn net.Conn) {
	defer conn.Close()

	if err := rtmpHandshake(conn); err != nil {
		m.logger.Warn("RTMP handshake failed", "error", err)
		return
	}

	session := &rtmpSession{
		conn:      conn,
		chunkSize: 128,
		streams:   make(map[uint32]*rtmpChunkStream),
	}

	var appName string
	var streamName string
	var flvWriter io.WriteCloser
	var cleanup func()
	var ffmpegCmd *exec.Cmd

	defer func() {
		if flvWriter != nil {
			_ = flvWriter.Close()
		}
		if ffmpegCmd != nil && ffmpegCmd.Process != nil {
			_ = ffmpegCmd.Process.Kill()
			_ = ffmpegCmd.Wait()
		}
		if cleanup != nil {
			cleanup()
		}
	}()

	for {
		msg, err := session.readMessage()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				m.logger.Info("RTMP connection ended", "station", streamName, "error", err)
			}
			return
		}

		switch msg.msgType {
		case 1: // Set Chunk Size
			if len(msg.payload) >= 4 {
				sz := binary.BigEndian.Uint32(msg.payload[:4]) & 0x7FFFFFFF
				if sz > 0 && sz <= 65536 {
					session.chunkSize = int(sz)
				}
			}
		case 20, 17: // AMF0 / AMF3 Command
			payload := msg.payload
			if msg.msgType == 17 && len(payload) > 0 {
				payload = payload[1:]
			}
			vals := decodeAMF0List(payload)
			if len(vals) == 0 {
				continue
			}
			cmd, _ := vals[0].(string)
			txID, _ := vals[1].(float64)

			switch cmd {
			case "connect":
				if len(vals) > 2 {
					if obj, ok := vals[2].(map[string]any); ok {
						if a, ok := obj["app"].(string); ok {
							appName = strings.Trim(a, "/")
						}
					}
				}
				_ = session.sendWindowAckSize(2500000)
				_ = session.sendSetPeerBandwidth(2500000)
				_ = session.sendSetChunkSize(4096)
				_ = session.sendCommand(0, "_result", txID, map[string]any{
					"fmsVer":       "FMS/3,0,1,123",
					"capabilities": 31.0,
				}, map[string]any{
					"level":          "status",
					"code":           "NetConnection.Connect.Success",
					"description":    "Connection succeeded.",
					"objectEncoding": 0.0,
				})
			case "createStream":
				_ = session.sendCommand(0, "_result", txID, nil, 1.0)
			case "publish":
				if len(vals) > 3 {
					if s, ok := vals[3].(string); ok {
						streamName = s
					}
				}
				stationID, streamKey := parseRTMPTarget(appName, streamName)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				bitrate, allowed, authErr := m.VerifyRTMPPublish(ctx, streamKey, stationID)
				cancel()
				if authErr != nil || !allowed {
					m.logger.Warn("RTMP publish rejected", "station", stationID, "error", authErr)
					_ = session.sendCommand(1, "onStatus", 0, nil, map[string]any{
						"level":       "error",
						"code":        "NetStream.Publish.BadName",
						"description": "Invalid stream key or station not in manual mode.",
					})
					return
				}

				encoderStdin, stopManual, err := m.StartManualIngest(stationID, bitrate)
				if err != nil {
					m.logger.Error("RTMP manual ingest start failed", "station", stationID, "error", err)
					return
				}
				cleanup = stopManual

				ffmpegCmd = exec.Command(
					m.ffmpegPath,
					"-hide_banner", "-loglevel", "error",
					"-f", "flv", "-i", "pipe:0",
					"-vn",
					"-f", "s16le", "-acodec", "pcm_s16le", "-ac", "2", "-ar", "44100",
					"pipe:1",
				)
				stdinPipe, err := ffmpegCmd.StdinPipe()
				if err != nil {
					return
				}
				ffmpegCmd.Stdout = encoderStdin
				if err := ffmpegCmd.Start(); err != nil {
					_ = stdinPipe.Close()
					m.logger.Error("RTMP ffmpeg decoder failed to start", "error", err)
					return
				}
				flvWriter = stdinPipe
				// Write FLV header (audio-only flag 0x04) + PreviousTagSize0
				_, _ = flvWriter.Write([]byte{'F', 'L', 'V', 0x01, 0x04, 0x00, 0x00, 0x00, 0x09, 0, 0, 0, 0})

				_ = session.sendCommand(1, "onStatus", 0, nil, map[string]any{
					"level":       "status",
					"code":        "NetStream.Publish.Start",
					"description": "Publishing live audio to Flixer Radio.",
				})
				m.logger.Info("RTMP publish started", "station", stationID, "bitrate", bitrate)
			case "deleteStream", "closeStream", "FCUnpublish":
				return
			}
		case 8: // Audio data
			if flvWriter != nil && len(msg.payload) > 0 {
				if err := writeFLVTag(flvWriter, 8, msg.timestamp, msg.payload); err != nil {
					return
				}
			}
		}
	}
}

func parseRTMPTarget(appName, streamName string) (stationID string, streamKey string) {
	// Support:
	// 1. rtmp://host:port/live/<stationId>?key=<globalKey>
	// 2. rtmp://host:port/<globalKey>/<stationId>
	rawName := strings.TrimSpace(streamName)
	if idx := strings.Index(rawName, "?"); idx != -1 {
		q, _ := url.ParseQuery(rawName[idx+1:])
		streamKey = q.Get("key")
		stationID = strings.TrimSpace(rawName[:idx])
	} else {
		stationID = rawName
	}
	if streamKey == "" && strings.HasPrefix(appName, "flx_") {
		streamKey = appName
	}
	return strings.ToLower(strings.Trim(stationID, "/")), strings.TrimSpace(streamKey)
}

func writeFLVTag(w io.Writer, tagType byte, timestamp uint32, data []byte) error {
	dataLen := len(data)
	var header [11]byte
	header[0] = tagType
	header[1] = byte(dataLen >> 16)
	header[2] = byte(dataLen >> 8)
	header[3] = byte(dataLen)
	header[4] = byte(timestamp >> 16)
	header[5] = byte(timestamp >> 8)
	header[6] = byte(timestamp)
	header[7] = byte(timestamp >> 24)
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	var prevSize [4]byte
	binary.BigEndian.PutUint32(prevSize[:], uint32(11+dataLen))
	_, err := w.Write(prevSize[:])
	return err
}

func rtmpHandshake(conn net.Conn) error {
	var c0c1 [1537]byte
	if _, err := io.ReadFull(conn, c0c1[:]); err != nil {
		return err
	}
	if c0c1[0] != rtmpVersion {
		return fmt.Errorf("unsupported RTMP version %d", c0c1[0])
	}
	var s0s1s2 [3073]byte
	s0s1s2[0] = rtmpVersion
	_, _ = rand.Read(s0s1s2[9:1537])
	copy(s0s1s2[1537:], c0c1[1:1537])
	if _, err := conn.Write(s0s1s2[:]); err != nil {
		return err
	}
	var c2 [1536]byte
	_, err := io.ReadFull(conn, c2[:])
	return err
}

type rtmpChunkStream struct {
	timestamp uint32
	msgLen    uint32
	msgType   byte
	streamID  uint32
	buf       bytes.Buffer
}

type rtmpMessage struct {
	msgType   byte
	timestamp uint32
	streamID  uint32
	payload   []byte
}

type rtmpSession struct {
	conn      net.Conn
	chunkSize int
	streams   map[uint32]*rtmpChunkStream
}

func (s *rtmpSession) readMessage() (*rtmpMessage, error) {
	for {
		var b [1]byte
		if _, err := io.ReadFull(s.conn, b[:]); err != nil {
			return nil, err
		}
		fmtType := (b[0] >> 6) & 0x03
		csid := uint32(b[0] & 0x3F)
		switch csid {
		case 0:
			var ext [1]byte
			if _, err := io.ReadFull(s.conn, ext[:]); err != nil {
				return nil, err
			}
			csid = uint32(ext[0]) + 64
		case 1:
			var ext [2]byte
			if _, err := io.ReadFull(s.conn, ext[:]); err != nil {
				return nil, err
			}
			csid = uint32(ext[1])*256 + uint32(ext[0]) + 64
		}

		cs := s.streams[csid]
		if cs == nil {
			cs = &rtmpChunkStream{}
			s.streams[csid] = cs
		}

		var tsDelta uint32
		switch fmtType {
		case 0:
			var h [11]byte
			if _, err := io.ReadFull(s.conn, h[:]); err != nil {
				return nil, err
			}
			cs.timestamp = uint32(h[0])<<16 | uint32(h[1])<<8 | uint32(h[2])
			cs.msgLen = uint32(h[3])<<16 | uint32(h[4])<<8 | uint32(h[5])
			cs.msgType = h[6]
			cs.streamID = binary.LittleEndian.Uint32(h[7:11])
			if cs.timestamp == 0xFFFFFF {
				var ext [4]byte
				if _, err := io.ReadFull(s.conn, ext[:]); err != nil {
					return nil, err
				}
				cs.timestamp = binary.BigEndian.Uint32(ext[:])
			}
		case 1:
			var h [7]byte
			if _, err := io.ReadFull(s.conn, h[:]); err != nil {
				return nil, err
			}
			tsDelta = uint32(h[0])<<16 | uint32(h[1])<<8 | uint32(h[2])
			cs.msgLen = uint32(h[3])<<16 | uint32(h[4])<<8 | uint32(h[5])
			cs.msgType = h[6]
			if tsDelta == 0xFFFFFF {
				var ext [4]byte
				if _, err := io.ReadFull(s.conn, ext[:]); err != nil {
					return nil, err
				}
				tsDelta = binary.BigEndian.Uint32(ext[:])
			}
			cs.timestamp += tsDelta
		case 2:
			var h [3]byte
			if _, err := io.ReadFull(s.conn, h[:]); err != nil {
				return nil, err
			}
			tsDelta = uint32(h[0])<<16 | uint32(h[1])<<8 | uint32(h[2])
			if tsDelta == 0xFFFFFF {
				var ext [4]byte
				if _, err := io.ReadFull(s.conn, ext[:]); err != nil {
					return nil, err
				}
				tsDelta = binary.BigEndian.Uint32(ext[:])
			}
			cs.timestamp += tsDelta
		case 3:
			// Continuation chunk; reuse previous header
		}

		remaining := int(cs.msgLen) - cs.buf.Len()
		if remaining <= 0 {
			cs.buf.Reset()
			remaining = int(cs.msgLen)
		}
		toRead := remaining
		if toRead > s.chunkSize {
			toRead = s.chunkSize
		}
		if toRead > 0 {
			tmp := make([]byte, toRead)
			if _, err := io.ReadFull(s.conn, tmp); err != nil {
				return nil, err
			}
			cs.buf.Write(tmp)
		}
		if cs.buf.Len() >= int(cs.msgLen) {
			payload := make([]byte, cs.buf.Len())
			copy(payload, cs.buf.Bytes())
			cs.buf.Reset()
			return &rtmpMessage{
				msgType:   cs.msgType,
				timestamp: cs.timestamp,
				streamID:  cs.streamID,
				payload:   payload,
			}, nil
		}
	}
}

func (s *rtmpSession) sendChunk(csid uint32, msgType byte, streamID uint32, payload []byte) error {
	var hdr [12]byte
	hdr[0] = byte(csid & 0x3F)
	hdr[4] = byte(len(payload) >> 16)
	hdr[5] = byte(len(payload) >> 8)
	hdr[6] = byte(len(payload))
	hdr[7] = msgType
	binary.LittleEndian.PutUint32(hdr[8:12], streamID)
	if _, err := s.conn.Write(hdr[:]); err != nil {
		return err
	}
	for off := 0; off < len(payload); {
		if off > 0 {
			if _, err := s.conn.Write([]byte{0xC0 | byte(csid&0x3F)}); err != nil {
				return err
			}
		}
		end := off + 4096
		if end > len(payload) {
			end = len(payload)
		}
		if _, err := s.conn.Write(payload[off:end]); err != nil {
			return err
		}
		off = end
	}
	return nil
}

func (s *rtmpSession) sendWindowAckSize(size uint32) error {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], size)
	return s.sendChunk(2, 5, 0, b[:])
}

func (s *rtmpSession) sendSetPeerBandwidth(size uint32) error {
	var b [5]byte
	binary.BigEndian.PutUint32(b[:4], size)
	b[4] = 2
	return s.sendChunk(2, 6, 0, b[:])
}

func (s *rtmpSession) sendSetChunkSize(size uint32) error {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], size)
	return s.sendChunk(2, 1, 0, b[:])
}

func (s *rtmpSession) sendCommand(streamID uint32, vals ...any) error {
	var buf bytes.Buffer
	for _, v := range vals {
		encodeAMF0(&buf, v)
	}
	return s.sendChunk(3, 20, streamID, buf.Bytes())
}

func encodeAMF0(buf *bytes.Buffer, v any) {
	switch val := v.(type) {
	case nil:
		buf.WriteByte(0x05)
	case string:
		buf.WriteByte(0x02)
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(len(val)))
		buf.Write(l[:])
		buf.WriteString(val)
	case float64:
		buf.WriteByte(0x00)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], math.Float64bits(val))
		buf.Write(b[:])
	case bool:
		buf.WriteByte(0x01)
		if val {
			buf.WriteByte(1)
		} else {
			buf.WriteByte(0)
		}
	case map[string]any:
		buf.WriteByte(0x03)
		for k, mv := range val {
			var l [2]byte
			binary.BigEndian.PutUint16(l[:], uint16(len(k)))
			buf.Write(l[:])
			buf.WriteString(k)
			encodeAMF0(buf, mv)
		}
		buf.Write([]byte{0, 0, 0x09})
	}
}

func decodeAMF0List(data []byte) []any {
	var out []any
	pos := 0
	for pos < len(data) {
		v, next := decodeAMF0(data, pos)
		if next <= pos {
			break
		}
		out = append(out, v)
		pos = next
	}
	return out
}

func decodeAMF0(data []byte, pos int) (any, int) {
	if pos >= len(data) {
		return nil, pos
	}
	t := data[pos]
	pos++
	switch t {
	case 0x00: // Number
		if pos+8 > len(data) {
			return nil, len(data)
		}
		bits := binary.BigEndian.Uint64(data[pos : pos+8])
		return math.Float64frombits(bits), pos + 8
	case 0x01: // Boolean
		if pos+1 > len(data) {
			return nil, len(data)
		}
		return data[pos] != 0, pos + 1
	case 0x02: // String
		if pos+2 > len(data) {
			return nil, len(data)
		}
		l := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		if pos+l > len(data) {
			return nil, len(data)
		}
		return string(data[pos : pos+l]), pos + l
	case 0x03: // Object
		obj := make(map[string]any)
		for pos+2 <= len(data) {
			l := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
			if l == 0 && pos < len(data) && data[pos] == 0x09 {
				pos++
				break
			}
			if pos+l > len(data) {
				break
			}
			k := string(data[pos : pos+l])
			pos += l
			val, next := decodeAMF0(data, pos)
			obj[k] = val
			pos = next
		}
		return obj, pos
	case 0x05, 0x06: // Null, Undefined
		return nil, pos
	case 0x08: // ECMA Array
		if pos+4 > len(data) {
			return nil, len(data)
		}
		pos += 4
		obj := make(map[string]any)
		for pos+2 <= len(data) {
			l := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
			if l == 0 && pos < len(data) && data[pos] == 0x09 {
				pos++
				break
			}
			if pos+l > len(data) {
				break
			}
			k := string(data[pos : pos+l])
			pos += l
			val, next := decodeAMF0(data, pos)
			obj[k] = val
			pos = next
		}
		return obj, pos
	default:
		return nil, len(data)
	}
}
