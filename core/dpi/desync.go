package dpi

import (
	"encoding/binary"
	"net"
	"time"
)

// WriteFragmentedTLS делит TLS ClientHello на два валидных TLS-фрейма
// и отправляет их отдельными TCP-сегментами, сбивая DPI-анализатор.
func WriteFragmentedTLS(conn net.Conn, clientHello []byte) error {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}

	// Если это не TLS Handshake или пакет слишком короткий — отправляем как есть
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

	// Режем payload на 2 части (2 байта в первом фрейме, остальное во втором)
	splitPos := 2
	part1 := buildTLSRecord(ver1, ver2, payload[:splitPos])
	part2 := buildTLSRecord(ver1, ver2, payload[splitPos:])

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

func buildTLSRecord(ver1, ver2 byte, payload []byte) []byte {
	rec := make([]byte, 5+len(payload))
	rec[0] = 0x16
	rec[1] = ver1
	rec[2] = ver2
	binary.BigEndian.PutUint16(rec[3:5], uint16(len(payload)))
	copy(rec[5:], payload)
	return rec
}
