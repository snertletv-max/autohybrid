package dpi

import (
	"encoding/binary"
	"net"
	"time"

	"github.com/snertletv-max/autohybrid/core/sni"
)

// WriteTCPSplitSNI делит нетронутый TLS ClientHello на 2 TCP-сегмента ровно посередине имени SNI.
// Заголовок TLS не изменяется, поэтому метод совместим со всеми серверами и CDN.
func WriteTCPSplitSNI(conn net.Conn, clientHello []byte) error {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	if len(clientHello) < 10 {
		_, err := conn.Write(clientHello)
		return err
	}

	_, sniStart, sniEnd := sni.ExtractWithOffset(clientHello)
	cut := len(clientHello) / 2
	if sniStart > 5 && sniEnd > sniStart+2 && sniEnd <= len(clientHello) {
		cut = (sniStart + sniEnd) / 2
	}
	if cut <= 1 || cut >= len(clientHello) {
		cut = 2
	}

	if _, err := conn.Write(clientHello[:cut]); err != nil {
		return err
	}
	time.Sleep(12 * time.Millisecond)
	_, err := conn.Write(clientHello[cut:])
	return err
}

// WriteTCPSplitMulti отправляет нетронутый ClientHello тремя TCP-сегментами (1 байт + до середины SNI + хвост).
func WriteTCPSplitMulti(conn net.Conn, clientHello []byte) error {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	if len(clientHello) < 12 {
		_, err := conn.Write(clientHello)
		return err
	}

	_, sniStart, sniEnd := sni.ExtractWithOffset(clientHello)
	cut := len(clientHello) / 2
	if sniStart > 5 && sniEnd > sniStart+2 && sniEnd <= len(clientHello) {
		cut = (sniStart + sniEnd) / 2
	}
	if cut <= 2 || cut >= len(clientHello) {
		cut = len(clientHello) / 2
	}

	if _, err := conn.Write(clientHello[:1]); err != nil {
		return err
	}
	time.Sleep(6 * time.Millisecond)
	if _, err := conn.Write(clientHello[1:cut]); err != nil {
		return err
	}
	time.Sleep(10 * time.Millisecond)
	_, err := conn.Write(clientHello[cut:])
	return err
}

// WriteTLSRecordSplitSNI делит TLS ClientHello на 2 валидные TLS-записи ровно внутри имени SNI.
func WriteTLSRecordSplitSNI(conn net.Conn, clientHello []byte) error {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	if len(clientHello) < 10 || clientHello[0] != 0x16 {
		_, err := conn.Write(clientHello)
		return err
	}

	recordLen := int(binary.BigEndian.Uint16(clientHello[3:5]))
	if len(clientHello) < 5+recordLen || recordLen < 20 {
		_, err := conn.Write(clientHello)
		return err
	}

	ver1, ver2 := clientHello[1], clientHello[2]
	payload := clientHello[5 : 5+recordLen]
	rest := clientHello[5+recordLen:]

	_, sniStart, sniEnd := sni.ExtractWithOffset(clientHello)
	cut := len(payload) / 2
	if sniStart >= 15 && sniEnd > sniStart+2 && sniEnd-5 <= len(payload) {
		cut = ((sniStart - 5) + (sniEnd - 5)) / 2
	}
	if cut < 10 || cut >= len(payload) {
		return WriteTLSRecordSplit2(conn, clientHello)
	}

	part1 := buildTLSRecord(ver1, ver2, payload[:cut])
	part2 := buildTLSRecord(ver1, ver2, payload[cut:])

	if _, err := conn.Write(part1); err != nil {
		return err
	}
	time.Sleep(12 * time.Millisecond)
	if _, err := conn.Write(part2); err != nil {
		return err
	}
	if len(rest) > 0 {
		_, err := conn.Write(rest)
		return err
	}
	return nil
}

// WriteTLSRecordSplit2 делит TLS-запись на 2 части на 2-м байте.
func WriteTLSRecordSplit2(conn net.Conn, clientHello []byte) error {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	if len(clientHello) < 10 || clientHello[0] != 0x16 {
		_, err := conn.Write(clientHello)
		return err
	}
	recordLen := int(binary.BigEndian.Uint16(clientHello[3:5]))
	if len(clientHello) < 5+recordLen || recordLen < 4 {
		_, err := conn.Write(clientHello)
		return err
	}

	ver1, ver2 := clientHello[1], clientHello[2]
	payload := clientHello[5 : 5+recordLen]
	rest := clientHello[5+recordLen:]

	part1 := buildTLSRecord(ver1, ver2, payload[:2])
	part2 := buildTLSRecord(ver1, ver2, payload[2:])

	if _, err := conn.Write(part1); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := conn.Write(part2); err != nil {
		return err
	}
	if len(rest) > 0 {
		_, err := conn.Write(rest)
		return err
	}
	return nil
}

// WriteSimpleSplitTLS отправляет нетронутый ClientHello двумя TCP-сегментами (2 байта + хвост).
func WriteSimpleSplitTLS(conn net.Conn, clientHello []byte) error {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	if len(clientHello) < 10 {
		_, err := conn.Write(clientHello)
		return err
	}

	if _, err := conn.Write(clientHello[:2]); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)
	_, err := conn.Write(clientHello[2:])
	return err
}

func buildTLSRecord(ver1, ver2 byte, payload []byte) []byte {
	rec := make([]byte, 5+len(payload))
	rec[0] = 0x16
	rec[1] = ver1
	rec[2] = ver2
	binary.BigEndian.PutUint16(rec[3:5], uint16(len(payload)))
	copy(rec[5:], payload)
	return rec
}
