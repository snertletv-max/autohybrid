package dpi

import (
	"encoding/binary"
	"net"
	"time"

	"github.com/snertletv-max/autohybrid/core/sni"
)

// WriteSimpleSplitTLS делит TLS ClientHello на 2 части на 2-м байте (открывает RuTracker и большинство DPI-сайтов).
func WriteSimpleSplitTLS(conn net.Conn, clientHello []byte) error {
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

// WriteFragmentedTLS дробит TLS ClientHello прямо внутри доменного имени SNI (для узлов с жёсткой проверкой SNI).
func WriteFragmentedTLS(conn net.Conn, clientHello []byte) error {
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

	cuts := []int{2}
	_, sniStart, sniEnd := sni.ExtractWithOffset(clientHello)
	if sniStart >= 5 && sniEnd > sniStart && sniEnd-5 <= len(payload) {
		sStart := sniStart - 5
		sEnd := sniEnd - 5
		candidates := []int{
			sStart + 2,
			sEnd - 10,
			sEnd - 5,
		}
		for _, c := range candidates {
			if c > sStart && c < sEnd && c > cuts[len(cuts)-1] {
				cuts = append(cuts, c)
			}
		}
	}

	prev := 0
	for _, cut := range cuts {
		part := buildTLSRecord(ver1, ver2, payload[prev:cut])
		if _, err := conn.Write(part); err != nil {
			return err
		}
		time.Sleep(5 * time.Millisecond)
		prev = cut
	}

	lastPart := buildTLSRecord(ver1, ver2, payload[prev:])
	if _, err := conn.Write(lastPart); err != nil {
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
