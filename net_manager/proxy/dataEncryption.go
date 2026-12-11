package proxy

import (
	"NetManager/clock"
	"NetManager/logger"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"net/netip"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// Data-plane encryption for the tunnel. In p2p mode every payload sent over the
// tunnel socket is sealed with XChaCha20-Poly1305 under a key derived from the
// network secret, and anything that fails to open on arrival is dropped. Packets
// that stay on this node (Datapath.forwardResult's local shortcut) never touch the
// socket and are not encrypted. Cluster mode leaves encryption off.

// DataEncryptionOverhead is what sealing adds to every tunneled packet: the
// nonce in front and the authentication tag behind.
const DataEncryptionOverhead = chacha20poly1305.NonceSizeX + chacha20poly1305.Overhead

// NewEncrypted is New with payload encryption on from the start. The TUN MTU is
// lowered by DataEncryptionOverhead, so a sealed full-size packet is no larger on
// the wire than a plain one and the host does not have to fragment it.
func NewEncrypted(localIP netip.Addr, key []byte) (*Tunnel, error) {
	configuration := loadConfiguration()
	configuration.Mtusize -= DataEncryptionOverhead
	tunnel := NewCustom(configuration, localIP)
	return tunnel, tunnel.EnableDataEncryption(key)
}

// DeriveDataKey derives the 32-byte data-plane key from the shared network secret.
func DeriveDataKey(secret string) []byte {
	sum := sha256.Sum256([]byte("oakestra-data-plane|" + secret))
	return sum[:]
}

// dataCrypt seals and opens tunnel payloads. The zero value is disabled. The
// cipher sits behind an atomic pointer because a revocation rotates the key
// while the read loops are running.
type dataCrypt struct {
	aead atomic.Pointer[cipher.AEAD]
	// previous is the cipher a rotation replaced. Members do not rotate at the same
	// instant, so what a peer sealed under the old key is still opened for a while.
	previous atomic.Pointer[retiredCipher]
}

// retiredCipher is a replaced cipher and when it stops being accepted, in coarse
// clock seconds.
type retiredCipher struct {
	aead  cipher.AEAD
	until int64
}

// DataKeyGrace is how long packets sealed under the previous key are still opened
// after a rotation. It covers the time a rotation takes to reach every member; a
// revoked node keeps that long before its traffic is dropped.
const DataKeyGrace = 60 * time.Second

// sealScratch holds the buffers one batch is sealed into, reused across batches.
type sealScratch struct {
	nonces []byte
	bufs   [][]byte
	out    [][]byte
}

// EnableDataEncryption turns on (or rotates) payload encryption with a 32-byte key.
func (t *Tunnel) EnableDataEncryption(key []byte) error {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return err
	}
	if old := t.crypt.aead.Swap(&aead); old != nil {
		t.crypt.previous.Store(&retiredCipher{aead: *old, until: time.Now().Add(DataKeyGrace).Unix()})
	}
	logger.InfoLogger().Println("Data-plane encryption enabled (XChaCha20-Poly1305) 🔒")
	return nil
}

// seal returns bufs encrypted into scratch-owned buffers, each prefixed with
// its random nonce, or bufs unchanged when encryption is off. The nonces for a
// whole batch come from one read of the system RNG. Returns nil, dropping the
// batch, if the RNG fails.
func (c *dataCrypt) seal(bufs [][]byte, s *sealScratch) [][]byte {
	sealer := c.aead.Load()
	if sealer == nil {
		return bufs
	}
	aead := *sealer
	nonceSize := aead.NonceSize()
	need := nonceSize * len(bufs)
	if cap(s.nonces) < need {
		s.nonces = make([]byte, need)
	}
	nonces := s.nonces[:need]
	if _, err := rand.Read(nonces); err != nil {
		logger.ErrorLogger().Println("data-plane nonce generation failed, dropping batch:", err)
		return nil
	}
	for len(s.bufs) < len(bufs) {
		s.bufs = append(s.bufs, nil)
	}
	s.out = s.out[:0]
	for i, plain := range bufs {
		nonce := nonces[i*nonceSize : (i+1)*nonceSize]
		sealed := aead.Seal(append(s.bufs[i][:0], nonce...), nonce, plain, nil)
		s.bufs[i] = sealed
		s.out = append(s.out, sealed)
	}
	return s.out
}

// open decrypts a received datagram in place and returns the plaintext, moved to
// the start of buf where the TUN envelope expects it. ok is false for a datagram
// that is truncated, tampered with or sealed under another key. With encryption
// off, buf is returned unchanged.
func (c *dataCrypt) open(buf []byte) (plain []byte, ok bool) {
	opener := c.aead.Load()
	if opener == nil {
		return buf, true
	}
	aead := *opener
	nonceSize := aead.NonceSize()
	if len(buf) < nonceSize+aead.Overhead() {
		return nil, false
	}
	// Opening in place destroys the ciphertext when it fails, so while a replaced key
	// is still accepted a copy is kept to try that one on. That is the minute after a
	// rotation; otherwise nothing is copied.
	old := c.previous.Load()
	if old != nil && clock.Unix() > old.until {
		c.previous.CompareAndSwap(old, nil)
		old = nil
	}
	var sealed []byte
	if old != nil {
		sealed = append(sealed, buf[nonceSize:]...)
	}
	plain, err := aead.Open(buf[nonceSize:nonceSize], buf[:nonceSize], buf[nonceSize:], nil)
	if err != nil && old != nil {
		plain, err = old.aead.Open(buf[nonceSize:nonceSize], buf[:nonceSize], sealed, nil)
	}
	if err != nil {
		return nil, false
	}
	return buf[:copy(buf, plain)], true
}
