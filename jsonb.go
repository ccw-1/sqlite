package sqlite

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

func jsonDecodeValue(v Value) (interface{}, error) {
	if v.Kind == KindBlob {
		return decodeJSONB(v.Bytes)
	}
	if v.Kind != KindText {
		return nil, fmt.Errorf("not JSON")
	}
	text := v.Text(EncUTF8)
	obj, err := jsonDecode(text)
	if err == nil {
		return obj, nil
	}
	translated, jerr := json5ToJSON(text)
	if jerr != nil {
		return nil, err
	}
	return jsonDecode(translated)
}

func jsonbHeader(typ byte, size int) []byte {
	switch {
	case size <= 11:
		return []byte{byte(size<<4) | typ}
	case size <= 0xff:
		return []byte{0xc0 | typ, byte(size)}
	case size <= 0xffff:
		return []byte{0xd0 | typ, byte(size >> 8), byte(size)}
	case uint64(size) <= 0xffffffff:
		b := []byte{0xe0 | typ, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(b[1:], uint32(size))
		return b
	default:
		b := []byte{0xf0 | typ, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint64(b[1:], uint64(size))
		return b
	}
}

func encodeJSONB(v interface{}) []byte {
	switch x := v.(type) {
	case nil:
		return []byte{0}
	case bool:
		if x {
			return []byte{1}
		}
		return []byte{2}
	case json.Number:
		s := string(x)
		typ := byte(3)
		if containsJSONFloat(s) {
			typ = 5
		}
		out := jsonbHeader(typ, len(s))
		return append(out, s...)
	case float64:
		s := formatRealText(x)
		out := jsonbHeader(5, len(s))
		return append(out, s...)
	case string:
		out := jsonbHeader(7, len(x))
		return append(out, x...)
	case []interface{}:
		var payload []byte
		for _, item := range x {
			payload = append(payload, encodeJSONB(item)...)
		}
		out := jsonbHeader(11, len(payload))
		return append(out, payload...)
	case map[string]interface{}:
		var payload []byte
		for k, item := range x {
			payload = append(payload, encodeJSONB(k)...)
			payload = append(payload, encodeJSONB(item)...)
		}
		out := jsonbHeader(12, len(payload))
		return append(out, payload...)
	}
	return []byte{0}
}

func containsJSONFloat(s string) bool {
	for _, c := range s {
		if c == '.' || c == 'e' || c == 'E' {
			return true
		}
	}
	return false
}

func jsonbElement(b []byte) (payloadOff, payloadLen, total int, typ byte, err error) {
	if len(b) == 0 {
		return 0, 0, 0, 0, fmt.Errorf("empty JSONB")
	}
	h := b[0]
	typ = h & 0x0f
	sz := int(h >> 4)
	head := 1
	switch sz {
	case 12:
		if len(b) < 2 {
			return 0, 0, 0, 0, fmt.Errorf("short JSONB header")
		}
		sz = int(b[1])
		head = 2
	case 13:
		if len(b) < 3 {
			return 0, 0, 0, 0, fmt.Errorf("short JSONB header")
		}
		sz = int(binary.BigEndian.Uint16(b[1:3]))
		head = 3
	case 14:
		if len(b) < 5 {
			return 0, 0, 0, 0, fmt.Errorf("short JSONB header")
		}
		sz = int(binary.BigEndian.Uint32(b[1:5]))
		head = 5
	case 15:
		if len(b) < 9 {
			return 0, 0, 0, 0, fmt.Errorf("short JSONB header")
		}
		v := binary.BigEndian.Uint64(b[1:9])
		if v > uint64(len(b)) {
			return 0, 0, 0, 0, fmt.Errorf("JSONB payload too large")
		}
		sz = int(v)
		head = 9
	}
	if typ > 12 {
		return 0, 0, 0, 0, fmt.Errorf("bad JSONB type")
	}
	if head+sz > len(b) {
		return 0, 0, 0, 0, fmt.Errorf("JSONB payload runs past input")
	}
	return head, sz, head + sz, typ, nil
}

func decodeJSONB(b []byte) (interface{}, error) {
	off, size, total, typ, err := jsonbElement(b)
	if err != nil {
		return nil, err
	}
	if total != len(b) {
		return nil, fmt.Errorf("trailing JSONB data")
	}
	payload := b[off : off+size]
	switch typ {
	case 0:
		return nil, nil
	case 1:
		return true, nil
	case 2:
		return false, nil
	case 3, 5:
		return json.Number(string(payload)), nil
	case 4:
		txt := string(payload)
		sign := int64(1)
		if strings.HasPrefix(txt, "-") {
			sign = -1
			txt = txt[1:]
		}
		n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimPrefix(txt, "0x"), "0X"), 16, 64)
		if err != nil {
			return nil, err
		}
		return json.Number(strconv.FormatInt(sign*n, 10)), nil
	case 6:
		f, err := strconv.ParseFloat(string(payload), 64)
		if err != nil {
			return nil, err
		}
		return json.Number(formatRealText(f)), nil
	case 7, 10:
		return string(payload), nil
	case 8, 9:
		var s string
		if err := jsonUnmarshalString(payload, &s); err != nil {
			return nil, err
		}
		return s, nil
	case 11:
		var arr []interface{}
		for len(payload) > 0 {
			s, n, err := jsonbDecodePrefix(payload)
			if err != nil {
				return nil, err
			}
			arr = append(arr, s)
			payload = payload[n:]
		}
		return arr, nil
	case 12:
		obj := make(map[string]interface{})
		for len(payload) > 0 {
			k, n, err := jsonbDecodePrefix(payload)
			if err != nil {
				return nil, err
			}
			key, ok := k.(string)
			if !ok {
				return nil, fmt.Errorf("JSONB object key is not text")
			}
			payload = payload[n:]
			val, m, err := jsonbDecodePrefix(payload)
			if err != nil {
				return nil, err
			}
			obj[key] = val
			payload = payload[m:]
		}
		return obj, nil
	}
	return nil, fmt.Errorf("unsupported JSONB type")
}

func jsonbDecodePrefix(b []byte) (interface{}, int, error) {
	_, _, total, _, err := jsonbElement(b)
	if err != nil {
		return nil, 0, err
	}
	v, err := decodeJSONB(b[:total])
	return v, total, err
}

func jsonUnmarshalString(payload []byte, out *string) error {
	var b []byte
	b = append(b, '"')
	b = append(b, payload...)
	b = append(b, '"')
	return json.Unmarshal(b, out)
}
