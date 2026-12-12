package qoder

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5" //nolint:gosec // Qoder COSY 协议固定使用 MD5 签名，不可替换。
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// serverPublicKeyPEM is the RSA public key the Qoder gateway uses to unwrap the
// per-request AES key. It is a protocol constant, not a credential.
const serverPublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDA8iMH5c02LilrsERw9t6Pv5Nc
4k6Pz1EaDicBMpdpxKduSZu5OANqUq8er4GM95omAGIOPOh+Nx0spthYA2BqGz+l
6HRkPJ7S236FZz73In/KVuLnwI8JJ2CbuJap8kvheCCZpmAWpb/cPx/3Vr/J6I17
XcW+ML9FoCI6AOvOzwIDAQAB
-----END PUBLIC KEY-----`

const (
	cosyVersion      = "1.1.111"
	cosyClientType   = "5"
	cosyMachineType  = "5"
	cosyClientIP     = "127.0.0.1"
	cosyDataPolicy   = "disagree"
	cosyLoginVersion = "v2"
	cosyAlgoPrefix   = "/algo"
	cosyPayloadVer   = "v1"
	cosyMachineSalt  = "machine"
	cosyHostnameSalt = "hostname"
)

// machineOSFor spells the platform the way the reference CLI does.
//
// Only darwin/arm64 (aarch64_darwin) was verified against the live service; the
// other spellings follow the reference client and are untested.
func machineOSFor(goos, goarch string) string {
	arch := "x86_64"
	if goarch == "arm64" {
		arch = "aarch64"
	}

	switch goos {
	case "windows":
		return "x86_64_win32"
	case "darwin":
		return arch + "_darwin"
	default:
		return arch + "_linux"
	}
}

// machineOS is the platform this process presents. It must describe the host
// truthfully: a fixed value would make every deployment claim one platform.
func machineOS() string {
	return machineOSFor(runtime.GOOS, runtime.GOARCH)
}

// serverPublicKey is parsed once; the PEM is a compile-time constant.
var serverPublicKey = mustParsePublicKey()

func mustParsePublicKey() *rsa.PublicKey {
	block, _ := pem.Decode([]byte(serverPublicKeyPEM))
	if block == nil {
		panic("qoder: invalid COSY server public key PEM")
	}

	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		panic("qoder: invalid COSY server public key: " + err.Error())
	}

	pub, ok := key.(*rsa.PublicKey)
	if !ok {
		panic("qoder: COSY server public key is not RSA")
	}

	return pub
}

// md5Hex is the digest primitive the COSY signature is built on.
func md5Hex(parts ...string) string {
	h := md5.New() //nolint:gosec // protocol requirement.
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
	}

	return hex.EncodeToString(h.Sum(nil))
}

// md5HexBytes is md5Hex over byte slices, so a large body is hashed in place.
func md5HexBytes(parts ...[]byte) string {
	h := md5.New() //nolint:gosec // protocol requirement.
	for _, p := range parts {
		_, _ = h.Write(p)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// deriveID mirrors the reference client: md5(salt:uid) reshaped into a UUID with
// version nibble 4 and variant nibble a.
func deriveID(uid, salt string) string {
	if uid == "" {
		uid = "anonymous"
	}

	hash := md5Hex(salt + ":" + uid)
	hash = hash[:12] + "4" + hash[13:16] + "a" + hash[17:]

	return fmt.Sprintf("%s-%s-%s-%s-%s", hash[0:8], hash[8:12], hash[12:16], hash[16:20], hash[20:32])
}

func deriveMachineHostname(uid string) string {
	if uid == "" {
		uid = "anonymous"
	}

	return "DESKTOP-" + strings.ToUpper(md5Hex(cosyHostnameSalt + ":" + uid)[:7])
}

// randomUUID returns a RFC 4122 v4 UUID string.
func randomUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("qoder: unable to read random bytes: " + err.Error())
	}

	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// randomHex returns n random bytes rendered as lowercase hex.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("qoder: unable to read random bytes: " + err.Error())
	}

	return hex.EncodeToString(b)
}

// cosyUserInfo is the identity blob encrypted into the COSY payload.
type cosyUserInfo struct {
	UID              string `json:"uid"`
	SecurityOAuthTok string `json:"security_oauth_token"`
	Name             string `json:"name"`
	Aid              string `json:"aid"`
	Email            string `json:"email"`
}

type cosyPayload struct {
	Version     string `json:"version"`
	RequestID   string `json:"requestId"`
	Info        string `json:"info"`
	CosyVersion string `json:"cosyVersion"`
	IdeVersion  string `json:"ideVersion"`
}

// signaturePath strips the /algo prefix the HTTP route carries but the signature does not.
func signaturePath(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "/"
	}

	path := parsed.Path
	if path == "" {
		return "/"
	}

	return strings.TrimPrefix(path, cosyAlgoPrefix)
}

// aesEncryptCBCBase64 encrypts with key == iv, matching the reference client.
func aesEncryptCBCBase64(plaintext, key string) (string, error) {
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", fmt.Errorf("qoder: invalid AES key: %w", err)
	}

	plain := []byte(plaintext)
	padded := pkcs7Pad(plain, block.BlockSize())

	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(key)).CryptBlocks(out, padded)

	return base64.StdEncoding.EncodeToString(out), nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padding := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+padding)
	copy(out, data)

	for i := len(data); i < len(out); i++ {
		out[i] = byte(padding)
	}

	return out
}

// buildCosyHeaders produces the COSY authentication headers for a PAT-backed request.
// The returned headers already include Authorization and must not be overwritten.
//
// includeMachineHostname must be true only for the inference stream: the reference
// client tags that one request with Cosy-Machinehostname and sends every other COSY
// request (model list, metadata) without it.
func buildCosyHeaders(
	body []byte,
	rawURL string,
	creds *patCredentials,
	includeMachineHostname bool,
) (http.Header, error) {
	if creds == nil || creds.UserID == "" {
		return nil, fmt.Errorf("qoder: COSY signing requires a user id")
	}

	if creds.JobToken == "" {
		return nil, fmt.Errorf("qoder: COSY signing requires a job token")
	}

	aesKey := randomHex(8) // 16 hex chars == 16 ASCII bytes == AES-128 key.

	info := cosyUserInfo{
		UID:              creds.UserID,
		SecurityOAuthTok: creds.JobToken,
		Name:             creds.Name,
		Aid:              "",
		Email:            creds.Email,
	}

	infoJSON, err := json.Marshal(info)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to marshal COSY identity: %w", err)
	}

	infoB64, err := aesEncryptCBCBase64(string(infoJSON), aesKey)
	if err != nil {
		return nil, err
	}

	cosyKeyBytes, err := rsa.EncryptPKCS1v15(rand.Reader, serverPublicKey, []byte(aesKey))
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to encrypt COSY key: %w", err)
	}

	cosyKey := base64.StdEncoding.EncodeToString(cosyKeyBytes)

	payload := cosyPayload{
		Version:     cosyPayloadVer,
		RequestID:   randomUUID(),
		Info:        infoB64,
		CosyVersion: cosyVersion,
		IdeVersion:  "",
	}

	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to marshal COSY payload: %w", err)
	}

	payloadB64 := base64.StdEncoding.EncodeToString(payloadJSON)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	sigPath := signaturePath(rawURL)

	// The body is hashed in place: converting it to a string first would copy the
	// whole payload twice for a request that can carry a long conversation.
	signature := md5HexBytes(
		[]byte(payloadB64), []byte("\n"),
		[]byte(cosyKey), []byte("\n"),
		[]byte(timestamp), []byte("\n"),
		body, []byte("\n"),
		[]byte(sigPath),
	)

	machineID := deriveID(creds.UserID, cosyMachineSalt)

	headers := make(http.Header)
	headers.Set("Authorization", "Bearer COSY."+payloadB64+"."+signature)
	headers.Set("Cosy-Key", cosyKey)
	headers.Set("Cosy-User", creds.UserID)
	headers.Set("Cosy-Date", timestamp)
	headers.Set("Cosy-Version", cosyVersion)
	headers.Set("Cosy-Machineid", machineID)
	headers.Set("Cosy-Machinetoken", machineID)
	headers.Set("Cosy-Machinetype", cosyMachineType)
	headers.Set("Cosy-Machineos", machineOS())

	if includeMachineHostname {
		headers.Set("Cosy-Machinehostname", deriveMachineHostname(creds.UserID))
	}
	headers.Set("Cosy-Clienttype", cosyClientType)
	headers.Set("Cosy-Clientip", cosyClientIP)
	headers.Set("Cosy-Bodyhash", md5HexBytes(body))
	headers.Set("Cosy-Bodylength", fmt.Sprintf("%d", len(body)))
	headers.Set("Cosy-Sigpath", sigPath)
	headers.Set("Cosy-Data-Policy", cosyDataPolicy)
	headers.Set("Cosy-Organization-Id", "")
	headers.Set("Cosy-Organization-Tags", "")
	headers.Set("Login-Version", cosyLoginVersion)
	headers.Set("X-Request-Id", randomUUID())

	return headers, nil
}
