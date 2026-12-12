package mediarelay

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"time"

	"github.com/pion/stun/v3"
	"github.com/piperhex/remoteai-admin/internal/relaywrite"
)

const stunHeaderBytes = 20
const channelHeaderBytes = 4
const maxFrameBytes = 65556

func channelData(frame []byte) bool {
	return len(frame) >= channelHeaderBytes && frame[0]&0xc0 == 0x40
}

func decode(frame []byte) (*stun.Message, bool, error) {
	if channelData(frame) {
		length := channelHeaderBytes + int(binary.BigEndian.Uint16(frame[2:4]))
		if length > len(frame) || len(frame) > (length+3)&^3 {
			return nil, false, errProtocol
		}
		return nil, true, nil
	}
	if len(frame) < stunHeaderBytes || len(frame) != stunHeaderBytes+int(binary.BigEndian.Uint16(frame[2:4])) {
		return nil, false, errProtocol
	}
	message := &stun.Message{Raw: frame}
	if message.Decode() != nil {
		return nil, false, errProtocol
	}
	media := message.Type.Class == stun.ClassIndication &&
		(message.Type.Method == stun.MethodSend || message.Type.Method == stun.MethodData)
	return message, media, nil
}

// TURN over TCP/TLS pads ChannelData to four bytes; STUN already carries a padded length.
func frameLength(header []byte) int {
	length := int(binary.BigEndian.Uint16(header[2:4]))
	if channelData(header) {
		return (length+3)&^3 + channelHeaderBytes
	}
	return length + stunHeaderBytes
}

func readFrame(reader io.Reader) ([]byte, error) {
	header := make([]byte, channelHeaderBytes)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, err
	}
	length := frameLength(header)
	if length > maxFrameBytes {
		return nil, errProtocol
	}
	frame := make([]byte, length)
	copy(frame, header)
	_, err := io.ReadFull(reader, frame[channelHeaderBytes:])
	return frame, err
}

// A partial next header or payload must never hold up a complete frame.
func readFrames(reader *bufio.Reader) ([][]byte, error) {
	first, err := readFrame(reader)
	if err != nil {
		return nil, err
	}
	frames, bytes := [][]byte{first}, len(first)
	for reader.Buffered() >= channelHeaderBytes && len(frames) < batchPackets {
		header, err := reader.Peek(channelHeaderBytes)
		if err != nil {
			return nil, err
		}
		length := frameLength(header)
		if length > reader.Buffered() || bytes+length > batchBytes {
			break
		}
		frame, err := readFrame(reader)
		if err != nil {
			return nil, err
		}
		frames = append(frames, frame)
		bytes += len(frame)
	}
	return frames, nil
}

func writeFrame(writer io.Writer, frame []byte) error {
	n, err := writer.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

func (c *connection) writeConnected(target net.Conn, frame []byte) error {
	if err := c.ctx.Err(); err != nil {
		return relaywrite.BeforeWrite(err)
	}
	if err := target.SetWriteDeadline(time.Now().Add(connectTimeout)); err != nil {
		return relaywrite.BeforeWrite(err)
	}
	return writeFrame(target, frame)
}

func (c *connection) writeDatagram(target net.PacketConn, address net.Addr, frame []byte) error {
	if err := c.ctx.Err(); err != nil {
		return relaywrite.BeforeWrite(err)
	}
	n, err := target.WriteTo(frame, address)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}
