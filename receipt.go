package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/gowebpki/jcs"
)

const zeroHash = "0000000000000000000000000000000000000000000000000000000000000000"

// receiptBody is the object that gets hashed (RFC 8785) and signed. Every number
// is a decimal string so other languages reproduce the same bytes.
type receiptBody struct {
	Version        int      `json:"version"`
	Seq            int64    `json:"seq"`
	IssuedAt       string   `json:"issued_at"`
	Market         string   `json:"market"`
	PostURL        string   `json:"post_url"`
	Caller         string   `json:"caller"`
	XVerified      bool     `json:"x_verified"`
	PostedAt       string   `json:"posted_at"`
	PostedAtSource string   `json:"posted_at_source"`
	Text           string   `json:"text"`
	TextSource     string   `json:"text_source"`
	Coin           apiCoin  `json:"coin"`
	Direction      string   `json:"direction"`
	TargetLabel    string   `json:"target_label"`
	TargetMult     string   `json:"target_mult"`
	Deadline       string   `json:"deadline"`
	DeadlineAsked  string   `json:"deadline_requested,omitempty"`
	ExtractedBy    string   `json:"extracted_by"`
	EditedFields   []string `json:"edited_fields"`
	PriceSource    string   `json:"price_source"`
	CallPrice      string   `json:"call_price"`
	Peak           string   `json:"peak"`
	PeakAt         string   `json:"peak_at"`
	Low            string   `json:"low"`
	LowAt          string   `json:"low_at"`
	Now            string   `json:"now"`
	HitAt          string   `json:"hit_at,omitempty"`
	Result         string   `json:"result"`
	USD100         string   `json:"usd_100"`
	Verdict        string   `json:"verdict"`
	PrevHash       string   `json:"prev_hash"`
}

type signedReceipt struct {
	Body      json.RawMessage `json:"body"`
	SHA256    string          `json:"sha256"`
	KeyID     string          `json:"key_id"`
	Signature string          `json:"signature"`
}

type signer struct {
	key ed25519.PrivateKey
}

func (s signer) publicKey() ed25519.PublicKey { return s.key.Public().(ed25519.PublicKey) }

func (s signer) keyID() string {
	digest := sha256.Sum256(s.publicKey())
	return hex.EncodeToString(digest[:])
}

// canonical returns the RFC 8785 form of v and its SHA-256 digest.
func canonical(v any) ([]byte, [32]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, [32]byte{}, err
	}
	out, err := jcs.Transform(data)
	if err != nil {
		return nil, [32]byte{}, err
	}
	return out, sha256.Sum256(out), nil
}

func (s signer) sign(digest [32]byte) string {
	return hex.EncodeToString(ed25519.Sign(s.key, digest[:]))
}

func (s signer) envelope(body []byte, digest [32]byte) signedReceipt {
	return signedReceipt{Body: body, SHA256: hex.EncodeToString(digest[:]), KeyID: s.keyID(), Signature: s.sign(digest)}
}

// verifySigned checks a stored body against its hash and signature.
func (s signer) verifySigned(body json.RawMessage, hash, signature string) bool {
	canon, digest, err := canonical(json.RawMessage(body))
	if err != nil || hex.EncodeToString(digest[:]) != hash || len(signature) != 128 {
		return false
	}
	sig, err := hex.DecodeString(signature)
	return err == nil && ed25519.Verify(s.publicKey(), digest[:], sig) && len(canon) > 0
}

func strictJSON(data io.Reader, dst any) error {
	decoder := json.NewDecoder(data)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

