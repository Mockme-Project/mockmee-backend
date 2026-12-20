package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/gowebpki/jcs"
)

type receiptBody struct {
	Version        int        `json:"version"`
	ID             string     `json:"id"`
	IssuedAt       string     `json:"issued_at"`
	Market         string     `json:"market"`
	PostedAtSource string     `json:"posted_at_source"`
	Payment        payment    `json:"payment"`
	Assessment     assessment `json:"assessment"`
}

type payment struct {
	Network       string `json:"network"`
	AmountZat     int64  `json:"amount_zat"`
	Confirmations int64  `json:"confirmations"`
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

func (s signer) issue(order orderRecord, confirmations int64, now time.Time) (signedReceipt, error) {
	body := receiptBody{
		Version: 1, ID: order.ID, IssuedAt: utc(now), Market: "ZEC/USD", PostedAtSource: "user_input",
		Payment:    payment{Network: "zcash:testnet", AmountZat: order.AmountZat, Confirmations: confirmations},
		Assessment: order.Assessment,
	}
	data, err := json.Marshal(body)
	if err != nil {
		return signedReceipt{}, err
	}
	canonical, err := jcs.Transform(data)
	if err != nil {
		return signedReceipt{}, err
	}
	digest := sha256.Sum256(canonical)
	return signedReceipt{
		Body: canonical, SHA256: hex.EncodeToString(digest[:]), KeyID: s.keyID(),
		Signature: hex.EncodeToString(ed25519.Sign(s.key, digest[:])),
	}, nil
}

func (s signer) verify(receipt signedReceipt) bool {
	if receipt.KeyID != s.keyID() || len(receipt.SHA256) != 64 || len(receipt.Signature) != 128 {
		return false
	}
	signature, err := hex.DecodeString(receipt.Signature)
	if err != nil {
		return false
	}
	canonical, err := jcs.Transform(receipt.Body)
	if err != nil {
		return false
	}
	digest := sha256.Sum256(canonical)
	if receipt.SHA256 != hex.EncodeToString(digest[:]) || !ed25519.Verify(s.publicKey(), digest[:], signature) {
		return false
	}
	var body receiptBody
	return strictJSON(bytes.NewReader(receipt.Body), &body) == nil &&
		body.Version == 1 && body.Market == "ZEC/USD" && body.Payment.Network == "zcash:testnet" &&
		body.Payment.AmountZat > 0 && body.Payment.Confirmations > 0
}

func (s signer) verifyFile(data []byte, receipt *signedReceipt) bool {
	if strictJSON(bytes.NewReader(data), receipt) != nil {
		return false
	}
	// Reject duplicate keys in the envelope before trusting the decoded fields.
	_, err := jcs.Transform(data)
	return err == nil && s.verify(*receipt)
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
