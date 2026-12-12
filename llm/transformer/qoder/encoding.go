package qoder

import "encoding/base64"

// Qoder's custom Base64: the standard alphabet is rotated (tail, middle, head)
// and every character is remapped onto a private alphabet, with '=' spelled '$'.
//
// The gateway's `Encode=1` routes expect the whole request body in this form, and
// the COSY signature covers the encoded bytes.
const (
	stdAlphabet    = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	customAlphabet = "_doRTgHZBKcGVjlvpC,@aFSx#DPuNJme&i*MzLOEn)sUrthbf%Y^w.(kIQyXqWA!"
	customPad      = '$'
)

// encodeTable maps a standard Base64 character to its custom-alphabet spelling.
// A zero entry means "not part of the alphabet", which never happens for output
// of base64.StdEncoding.
var encodeTable = func() [256]byte {
	var table [256]byte

	for i := range len(stdAlphabet) {
		table[stdAlphabet[i]] = customAlphabet[i]
	}

	table['='] = customPad

	return table
}()

// qoderEncode renders a request body the way the Qoder gateway expects it.
func qoderEncode(plain []byte) []byte {
	std := base64.StdEncoding.EncodeToString(plain)

	n := len(std)
	head := n / 3

	out := make([]byte, n)
	pos := 0

	// tail, then middle, then head: the rotation the reference client applies.
	for i := n - head; i < n; i++ {
		out[pos] = encodeTable[std[i]]
		pos++
	}

	for i := head; i < n-head; i++ {
		out[pos] = encodeTable[std[i]]
		pos++
	}

	for i := range head {
		out[pos] = encodeTable[std[i]]
		pos++
	}

	return out
}

// qoderDecode reverses qoderEncode. It exists so tests can prove the encoder
// round-trips and so a captured body can be inspected.
func qoderDecode(encoded []byte) ([]byte, error) {
	var reverse [256]byte

	for i := range len(stdAlphabet) {
		reverse[customAlphabet[i]] = stdAlphabet[i]
	}

	reverse[customPad] = '='

	std := make([]byte, len(encoded))
	for i, c := range encoded {
		mapped := reverse[c]
		if mapped == 0 {
			return nil, errInvalidEncoding
		}

		std[i] = mapped
	}

	n := len(std)
	head := n / 3

	original := make([]byte, n)
	copy(original, std[n-head:])
	copy(original[head:], std[head:n-head])
	copy(original[n-head:], std[:head])

	return base64.StdEncoding.DecodeString(string(original))
}

type encodingError struct{ msg string }

func (e *encodingError) Error() string { return e.msg }

var errInvalidEncoding = &encodingError{msg: "qoder: body is not in the custom Base64 alphabet"}
