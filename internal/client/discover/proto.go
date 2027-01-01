package discover

import (
	"encoding/binary"
	"errors"
)

// protoMessage is a decoded protobuf message: its fields in wire order. Akari reads
// a handful of fields from Grok's records, by number, and has no schema for them.
// Every getter returns the zero value for a field that is absent or of another
// type, and works on a nil message, so an absent message reads as an empty one.
type protoMessage []protoField

type protoField struct {
	number  uint64
	varint  uint64
	content []byte // set, if only to an empty slice, for a length-delimited field
}

var errProto = errors.New("not a valid protobuf message")

func parseProto(b []byte) (protoMessage, error) {
	m := protoMessage{}
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 || tag>>3 == 0 {
			return nil, errProto
		}
		b = b[n:]
		f := protoField{number: tag >> 3}
		switch tag & 7 {
		case 0:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return nil, errProto
			}
			f.varint, b = v, b[n:]
		case 2:
			size, n := binary.Uvarint(b)
			if n <= 0 || size > uint64(len(b)-n) {
				return nil, errProto
			}
			f.content, b = b[n:n+int(size):n+int(size)], b[n+int(size):]
		case 1, 5:
			width := 8
			if tag&7 == 5 {
				width = 4
			}
			if len(b) < width {
				return nil, errProto
			}
			b = b[width:]
		default:
			return nil, errProto
		}
		m = append(m, f)
	}
	return m, nil
}

// all returns every value of a repeated length-delimited field.
func (m protoMessage) all(number uint64) [][]byte {
	var out [][]byte
	for _, f := range m {
		if f.number == number && f.content != nil {
			out = append(out, f.content)
		}
	}
	return out
}

func (m protoMessage) bytes(number uint64) []byte {
	if all := m.all(number); len(all) > 0 {
		return all[len(all)-1]
	}
	return nil
}

func (m protoMessage) string(number uint64) string { return string(m.bytes(number)) }

func (m protoMessage) int(number uint64) int64 {
	var v uint64
	for _, f := range m {
		if f.number == number && f.content == nil {
			v = f.varint
		}
	}
	return int64(v)
}

// message returns a nested message, or nil when the field is absent.
func (m protoMessage) message(number uint64) (protoMessage, error) {
	raw := m.bytes(number)
	if raw == nil {
		return nil, nil
	}
	return parseProto(raw)
}
