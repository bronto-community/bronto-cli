package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
)

// SRP-6a as Cognito runs it for USER_SRP_AUTH, a port of
// amazon-cognito-identity-js. The password never leaves the machine: only
// a signature derived from it is sent.

var errBadChallenge = errors.New("the sign-in challenge was malformed")

// srpN is the 3072-bit group prime every Cognito user pool uses; g is 2.
var srpN, _ = new(big.Int).SetString(srpNHex, 16)

var srpG = big.NewInt(2)

const srpNHex = "FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74" +
	"020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F1437" +
	"4FE1356D6D51C245E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED" +
	"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3DC2007CB8A163BF05" +
	"98DA48361C55D39A69163FA8FD24CF5F83655D23DCA3AD961C62F356208552BB" +
	"9ED529077096966D670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B" +
	"E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9DE2BCBF695581718" +
	"3995497CEA956AE515D2261898FA051015728E5A8AAAC42DAD33170D04507A33" +
	"A85521ABDF1CBA64ECFB850458DBEF0A8AEA71575D060C7DB3970F85A6E1E4C7" +
	"ABF5AE8CDB0933D71E8C94E04A25619DCEE3D2261AD2EE6BF12FFA06D98A0864" +
	"D87602733EC86A64521F2B18177B200CBBE117577A615D6C770988C0BAD946E2" +
	"08E24FA074E5AB3143DB5BFCE0FD108E4B82D120A93AD2CAFFFFFFFFFFFFFFFF"

// srpPad is Cognito's hex padding: an even number of digits, and a leading
// 00 when the top bit is set (so the value reads as a positive integer).
func srpPad(h string) string {
	if len(h)%2 == 1 {
		return "0" + h
	}
	if h != "" && strings.ContainsRune("89abcdefABCDEF", rune(h[0])) {
		return "00" + h
	}
	return h
}

// srpHashInt is SHA-256 over the bytes a hex string encodes, as an integer.
func srpHashInt(h string) (*big.Int, error) {
	b, err := hex.DecodeString(h)
	if err != nil {
		return nil, errBadChallenge
	}
	sum := sha256.Sum256(b)
	return new(big.Int).SetBytes(sum[:]), nil
}

// srpA is the client's public value g^a mod N.
func srpA(a *big.Int) *big.Int { return new(big.Int).Exp(srpG, a, srpN) }

// srpSignature computes PASSWORD_CLAIM_SIGNATURE for a PASSWORD_VERIFIER
// challenge. poolName is the user pool id after the underscore.
func srpSignature(poolName, userID, password, saltHex, secretBlockB64, timestamp string, a, srvB *big.Int) (string, error) {
	if new(big.Int).Mod(srvB, srpN).Sign() == 0 {
		return "", errBadChallenge
	}
	k, err := srpHashInt(srpPad(srpNHex) + srpPad(srpG.Text(16)))
	if err != nil {
		return "", err
	}
	u, err := srpHashInt(srpPad(srpA(a).Text(16)) + srpPad(srvB.Text(16)))
	if err != nil {
		return "", err
	}
	if u.Sign() == 0 {
		return "", errBadChallenge
	}
	// The salt is padded as a number, as amazon-cognito-identity-js does:
	// leading zeros in the hex Cognito sends are dropped first.
	salt, ok := new(big.Int).SetString(saltHex, 16)
	if !ok {
		return "", errBadChallenge
	}
	// Cognito's SRP protocol fixes this step; it is not password storage.
	inner := sha256.Sum256([]byte(poolName + userID + ":" + password))
	x, err := srpHashInt(srpPad(salt.Text(16)) + hex.EncodeToString(inner[:]))
	if err != nil {
		return "", err
	}
	// S = (B - k*g^x) ^ (a + u*x) mod N
	base := new(big.Int).Exp(srpG, x, srpN)
	base.Mul(base, k).Sub(srvB, base).Mod(base, srpN)
	exp := new(big.Int).Mul(u, x)
	exp.Add(exp, a)
	S := base.Exp(base, exp, srpN)

	// HKDF-SHA256 with salt u, one 16-byte block, info "Caldera Derived Key".
	uBytes, _ := hex.DecodeString(srpPad(u.Text(16)))
	sBytes, _ := hex.DecodeString(srpPad(S.Text(16)))
	prk := hmacSHA256(uBytes, sBytes)
	key := hmacSHA256(prk, []byte("Caldera Derived Key\x01"))[:16]

	secretBlock, err := base64.StdEncoding.DecodeString(secretBlockB64)
	if err != nil {
		return "", errBadChallenge
	}
	msg := append([]byte(poolName+userID), secretBlock...)
	msg = append(msg, timestamp...)
	return base64.StdEncoding.EncodeToString(hmacSHA256(key, msg)), nil
}

func hmacSHA256(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(msg)
	return m.Sum(nil)
}
