package sni

import "encoding/binary"

// Extract извлекает доменное имя (SNI) из TLS ClientHello.
func Extract(data []byte) string {
	domain, _, _ := ExtractWithOffset(data)
	return domain
}

// ExtractWithOffset возвращает домен и его байтовые границы [start:end] внутри data.
func ExtractWithOffset(data []byte) (string, int, int) {
	if len(data) < 5 || data[0] != 0x16 {
		return "", 0, 0
	}
	recordLen := int(binary.BigEndian.Uint16(data[3:5]))
	if len(data) < 5+recordLen {
		return "", 0, 0
	}
	p := data[5 : 5+recordLen]
	if len(p) < 42 || p[0] != 0x01 {
		return "", 0, 0
	}
	pos := 38
	if pos >= len(p) {
		return "", 0, 0
	}
	sessionIDLen := int(p[pos])
	pos += 1 + sessionIDLen
	if pos+2 > len(p) {
		return "", 0, 0
	}
	cipherLen := int(binary.BigEndian.Uint16(p[pos : pos+2]))
	pos += 2 + cipherLen
	if pos+1 > len(p) {
		return "", 0, 0
	}
	compLen := int(p[pos])
	pos += 1 + compLen
	if pos+2 > len(p) {
		return "", 0, 0
	}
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
		if extType == 0x0000 && extLen > 5 {
			nameLen := int(binary.BigEndian.Uint16(p[pos+3 : pos+5]))
			if pos+5+nameLen <= end {
				start := 5 + pos + 5
				endPos := start + nameLen
				return string(data[start:endPos]), start, endPos
			}
		}
		pos += extLen
	}
	return "", 0, 0
}
