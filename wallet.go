package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const invoiceZat int64 = 2_000_000

type invoice struct {
	Address string `json:"address"`
	Orchard string `json:"orchard"`
}

type wallet interface {
	CreateInvoice(context.Context, int64) (invoice, error)
	Notes(context.Context, invoice) ([]walletNote, error)
}

type zallet struct {
	client                            *http.Client
	endpoint, user, password, account string
}

func (z zallet) rpc(ctx context.Context, method string, params []any, out any) error {
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "mockmee", "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, z.endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(z.user, z.password)
	response, err := z.client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: wallet HTTP %d", method, response.StatusCode)
	}
	var payload struct {
		ID     string          `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&payload); err != nil {
		return err
	}
	if payload.Error != nil {
		return fmt.Errorf("%s: wallet RPC code %d", method, payload.Error.Code)
	}
	if payload.ID != "mockmee" || len(payload.Result) == 0 || bytes.Equal(payload.Result, []byte("null")) {
		return fmt.Errorf("%s: invalid wallet response", method)
	}
	return json.Unmarshal(payload.Result, out)
}

func (z zallet) checkTestnet(ctx context.Context) error {
	_, err := z.CreateInvoice(ctx, 0)
	return err
}

func (z zallet) CreateInvoice(ctx context.Context, index int64) (invoice, error) {
	var addr struct {
		Address string `json:"address"`
	}
	if err := z.rpc(ctx, "z_getaddressforaccount", []any{z.account, []string{"orchard"}, index}, &addr); err != nil {
		return invoice{}, err
	}
	if !testnetUnifiedAddress(addr.Address) {
		return invoice{}, errors.New("wallet did not return a testnet unified address")
	}

	var receivers struct {
		Orchard string `json:"orchard"`
		Sapling string `json:"sapling"`
		P2PKH   string `json:"p2pkh"`
		P2SH    string `json:"p2sh"`
	}
	if err := z.rpc(ctx, "z_listunifiedreceivers", []any{addr.Address}, &receivers); err != nil {
		return invoice{}, err
	}
	if receivers.Orchard != addr.Address || receivers.Sapling != "" || receivers.P2PKH != "" || receivers.P2SH != "" {
		return invoice{}, errors.New("expected an Orchard-only testnet address")
	}
	return invoice{Address: addr.Address, Orchard: receivers.Orchard}, nil
}

func testnetUnifiedAddress(address string) bool {
	return strings.HasPrefix(address, "utest1") && len(address) > 30 && len(address) < 512 &&
		strings.IndexFunc(address, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') }) == -1
}

type walletNote struct {
	TxID           string    `json:"txid"`
	Pool           string    `json:"pool"`
	OutputIndex    *int64    `json:"outindex"`
	ValueZat       *int64    `json:"valueZat"`
	Address        string    `json:"address"`
	Confirmations  int64     `json:"confirmations"`
	MinedAt        time.Time `json:"-"`
	WalletInternal bool      `json:"walletInternal"`
	Change         bool      `json:"change"`
}

func (z zallet) Notes(ctx context.Context, inv invoice) ([]walletNote, error) {
	var notes []walletNote
	err := z.rpc(ctx, "z_listunspent", []any{0, 9999999, true, []string{inv.Address}}, &notes)
	return notes, err
}

func (n walletNote) identity() (string, error) {
	id, err := hex.DecodeString(n.TxID)
	if err != nil || len(id) != 32 || n.OutputIndex == nil || *n.OutputIndex < 0 {
		return "", errors.New("wallet note is missing a valid output identifier")
	}
	return fmt.Sprintf("%s:%s:%d", n.Pool, strings.ToLower(n.TxID), *n.OutputIndex), nil
}

func (n walletNote) zatoshi() (int64, error) {
	if n.ValueZat == nil {
		return 0, errors.New("wallet note is missing its integer value")
	}
	return *n.ValueZat, nil
}

func paymentURI(address string, amount int64) string {
	return fmt.Sprintf("zcash:%s?amount=%d.%08d", address, amount/100_000_000, amount%100_000_000)
}
