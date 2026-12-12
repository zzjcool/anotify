// Package authtest 提供一个软件 WebAuthn 认证器（真实 P-256 密钥签 assertion），
// 让复核管线在测试里真的跑一遍验签（#598⑤ review：仓库没有 ceremony 夹具）。
package authtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"

	"github.com/zzjcool/anotify/internal/store"
)

// RPID / Origin 必须与测试里 auth.Config 的对应字段一致：验签时两端各自核对。
const (
	RPID   = "localhost"
	Origin = "http://localhost"
)

// Authenticator 是一枚只做 assertion 的软件凭证（注册路径由既有用例覆盖）。
type Authenticator struct {
	key    *ecdsa.PrivateKey
	credID []byte

	SignCount  uint32
	UserHandle []byte
}

// New 生成一枚随机凭证（P-256 / ES256）。
func New() (*Authenticator, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	return &Authenticator{key: key, credID: id}, nil
}

// CredentialID 返回 base64url 编码的凭证 ID（与 store.Passkey.ID 同一口径）。
func (a *Authenticator) CredentialID() string {
	return base64.RawURLEncoding.EncodeToString(a.credID)
}

// Passkey 构造一条可落库的凭证行；createdAt 由调用方决定（复核用例要造「会话之前 /
// 本次会话里才登记」两种凭证）。
func (a *Authenticator) Passkey(userID, name string, createdAt int64) (*store.Passkey, error) {
	cose, err := a.publicKeyCOSE()
	if err != nil {
		return nil, err
	}
	return &store.Passkey{
		ID:             a.CredentialID(),
		UserID:         userID,
		PublicKey:      cose,
		SignCount:      0,
		Name:           name,
		Transports:     []string{"internal"},
		BackupEligible: false,
		CreatedAt:      createdAt,
	}, nil
}

// publicKeyCOSE 是 COSE_Key（EC2 / ES256 / P-256）的标准编码：{1:2, 3:-7, -1:1, -2:x, -3:y}。
func (a *Authenticator) publicKeyCOSE() ([]byte, error) {
	x := a.key.X.FillBytes(make([]byte, 32))
	y := a.key.Y.FillBytes(make([]byte, 32))
	return webauthncbor.Marshal(map[int64]any{
		1:  int64(2),  // kty: EC2
		3:  int64(-7), // alg: ES256
		-1: int64(1),  // crv: P-256
		-2: x,
		-3: y,
	})
}

// Assertion 用 BeginStepUpAssertion 返回的 options 签一条 assertion，返回可直接 POST 的 JSON 体。
func (a *Authenticator) Assertion(options *protocol.CredentialAssertion) ([]byte, error) {
	clientDataJSON, err := json.Marshal(map[string]any{
		"type":        "webauthn.get",
		"challenge":   options.Response.Challenge.String(),
		"origin":      Origin,
		"crossOrigin": false,
	})
	if err != nil {
		return nil, err
	}

	// authenticatorData: rpIdHash(32) | flags(1) | signCount(4)；UP|UV 必须都置位。
	rpIDHash := sha256.Sum256([]byte(RPID))
	authData := make([]byte, 37)
	copy(authData, rpIDHash[:])
	authData[32] = 0x01 | 0x04
	binary.BigEndian.PutUint32(authData[33:], a.SignCount)

	clientDataHash := sha256.Sum256(clientDataJSON)
	signed := append(append([]byte{}, authData...), clientDataHash[:]...)
	// SignASN1 的第三参数是摘要，不是消息（webauthncose 验签侧同样先 sha256）。
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		return nil, err
	}

	return json.Marshal(protocol.CredentialAssertionResponse{
		PublicKeyCredential: protocol.PublicKeyCredential{
			Credential: protocol.Credential{
				ID:   a.CredentialID(),
				Type: string(protocol.PublicKeyCredentialType),
			},
			RawID: protocol.URLEncodedBase64(a.credID),
		},
		AssertionResponse: protocol.AuthenticatorAssertionResponse{
			AuthenticatorResponse: protocol.AuthenticatorResponse{ClientDataJSON: clientDataJSON},
			AuthenticatorData:     authData,
			Signature:             sig,
			UserHandle:            protocol.URLEncodedBase64(a.UserHandle),
		},
	})
}
