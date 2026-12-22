package sqlite

// Null returns a NULL value.
func Null() Value { return Value{Kind: KindNull} }

// Int returns an integer value.
func Int(v int64) Value { return Value{Kind: KindInt, Int: v} }

// Float returns a real value.
func Float(v float64) Value { return Value{Kind: KindFloat, Float: v} }

// Text returns a text value. The bytes are UTF-8, the encoding SQLite uses in
// every database this package creates.
func Text(s string) Value { return Value{Kind: KindText, Bytes: []byte(s)} }

// Blob returns a blob value.
func Blob(b []byte) Value { return Value{Kind: KindBlob, Bytes: b} }

// AsText decodes a text value with enc. Non-text values return "".
func (v Value) AsText(enc TextEncoding) string { return v.Text(enc) }
