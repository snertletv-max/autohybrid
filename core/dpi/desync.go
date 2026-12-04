package dpi

import (
	"encoding/binary"
	"net"
	"time"

	"github.com/snertletv-max/autohybrid/core/sni"
)

// WriteSimpleSplitTLS отправляет нетронутый TLS ClientHello двумя TCP-пакетами (разрез на 2-м байте).
// Полностью валидно для всех TLS-серверов, включая RuTracker и Cloudflare.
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

// WriteTCPSplitSNI режет TCP-поток ровно посередине доменного имени SNI, не меняя структуру TLS-записи.
func WriteTCPSplitSNI(conn net.Conn, clientHello []byte) error {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	_, sniStart, sniEnd := sni.ExtractWithOffset(clientHello)
	if sniStart <= 0 || sniEnd <= sniStart+1 || sniEnd > len(clientHello) {
		return WriteSimpleSplitTLS(conn, clientHello)
	}

	mid := (sniStart + sniEnd) / 2
	if _, err := conn.Write(clientHello[:mid]); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)

	_, err := conn.Write(clientHello[mid:])
	return err
}

// WriteFragmentedTLS делит TLS-запись строго внутри SNI (после 4-байтового заголовка Handshake).
func WriteFragmentedTLS(conn net.Conn, clientHello []byte) error {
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
		cut = (sniStart - 5) + 2
	}
	if cut < 10 || cut >= len(payload) {
		return WriteSimpleSplitTLS(conn, clientHello)
	}

	part1 := buildTLSRecord(ver1, ver2, payload[:cut])
	part2 := buildTLSRecord(ver1, ver2, payload[cut:])

	if _, err := conn.Write(part1); err != nil {
		return err
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := conn.Write(part2); err != nil {
		return err
	}
	if len(rest) > 0 {
		_, err := conn.Write(rest)
		return err
	}
	return nil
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
