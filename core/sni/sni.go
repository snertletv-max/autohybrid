package sni

import "encoding/binary"

// Extract извлекает доменное имя (SNI) из TLS ClientHello.
func Extract(data []byte) string {
	if len(data) < 5 || data[0] != 0x16 {
		return ""
	}
	recordLen := int(binary.BigEndian.Uint16(data[3:5]))
	if len(data) < 5+recordLen {
		return ""
	}
	p := data[5 : 5+recordLen]
	// Handshake type 0x01 = ClientHello
	if len(p) < 42 || p[0] != 0x01 {
		return ""
	}
	pos := 38 // 4 (handshake header) + 2 (version) + 32 (random)
	if pos >= len(p) {
		return ""
	}
	// Session ID
	sessionIDLen := int(p[pos])
	pos += 1 + sessionIDLen
	if pos+2 > len(p) {
		return ""
	}
	// Cipher Suites
	cipherLen := int(binary.BigEndian.Uint16(p[pos : pos+2]))
	pos += 2 + cipherLen
	if pos+1 > len(p) {
		return ""
	}
	// Compression Methods
	compLen := int(p[pos])
	pos += 1 + compLen
	if pos+2 > len(p) {
		return ""
	}
	// Extensions
	extTotalLen := int(binary.BigEndian.Uint16(p[pos : pos+2]))
	pos += 2
	end := pos + extTotalLen
	if end > len(p) {
		end = len(p)
	}
	for pos+4 <= end {
		extType := binary.BigEndian.Uint16(p[pos : pos+2])
		extLen := int(binary.BigEndian.Uint16(p[pos+2 : pos+4]))
		pos += 4
		if pos+extLen > end {
			break
		}
		if extType == 0x0000 && extLen > 5 { // server_name
			nameLen := int(binary.BigEndian.Uint16(p[pos+3 : pos+5]))
			if pos+5+nameLen <= end {
				return string(p[pos+5 : pos+5+nameLen])
			}
		}
		pos += extLen
	}
	return ""
}
