// Package backup writes and reads the one file that carries a host's setup to another host.
//
// The file is encrypted as a whole with a key made from a passphrase (Argon2id) and AES-256-GCM; the header is
// authenticated too, so a changed byte anywhere makes the file refuse to open. The host's own sealing key is never in it.
package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/crypto/argon2"
)

// Version is the newest file version this program writes and reads.
const Version = 1

const (
	magic      = "GCBACKUP"
	saltSize   = 16
	headerSize = len(magic) + 2 + saltSize + 4 + 4 + 1 + 12 // magic, version, salt, time, memory KiB, threads, nonce
	// Argon2id settings written into a new file. A file brings its own, within these limits, so that a file made later with
	// harder settings still opens and a hostile one cannot ask for a gigabyte.
	argonTime    = 3
	argonMemory  = 64 * 1024
	argonThreads = 4
	maxTime      = 10
	maxMemory    = 256 * 1024
	maxThreads   = 16
	// MinPassphrase is the shortest passphrase an export takes.
	MinPassphrase = 12
)

// Errors a caller can tell apart.
var (
	ErrNotBackup = errors.New("this is not a Ground Control backup file")
	ErrDamaged   = errors.New("wrong passphrase, or the file is damaged or was changed")
)

// ErrNewer is returned for a file made by a newer version.
type ErrNewer struct{ File int }

func (e ErrNewer) Error() string {
	return fmt.Sprintf("this backup is file version %d; this host reads up to version %d. Update Ground Control, then try again", e.File, Version)
}

func key(passphrase string, salt []byte, t, m uint32, p uint8) []byte {
	return argon2.IDKey([]byte(passphrase), salt, t, m, p, 32)
}

// Encrypt returns the file for plain.
func Encrypt(plain []byte, passphrase string) ([]byte, error) {
	if len([]rune(passphrase)) < MinPassphrase {
		return nil, fmt.Errorf("the passphrase needs at least %d characters", MinPassphrase)
	}
	head := make([]byte, headerSize)
	copy(head, magic)
	binary.BigEndian.PutUint16(head[len(magic):], Version)
	salt := head[len(magic)+2 : len(magic)+2+saltSize]
	nonce := head[headerSize-12:]
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	off := len(magic) + 2 + saltSize
	binary.BigEndian.PutUint32(head[off:], argonTime)
	binary.BigEndian.PutUint32(head[off+4:], argonMemory)
	head[off+8] = argonThreads
	gcm, err := newGCM(key(passphrase, salt, argonTime, argonMemory, argonThreads))
	if err != nil {
		return nil, err
	}
	return gcm.Seal(head, nonce, plain, head), nil // the header is the associated data
}

// Decrypt opens a file.
func Decrypt(file []byte, passphrase string) ([]byte, error) {
	if len(file) < headerSize+16 || string(file[:len(magic)]) != magic {
		return nil, ErrNotBackup
	}
	if v := int(binary.BigEndian.Uint16(file[len(magic):])); v > Version {
		return nil, ErrNewer{v}
	} else if v < 1 {
		return nil, ErrNotBackup
	}
	off := len(magic) + 2 + saltSize
	t, m, p := binary.BigEndian.Uint32(file[off:]), binary.BigEndian.Uint32(file[off+4:]), file[off+8]
	if t < 1 || t > maxTime || m < 8 || m > maxMemory || p < 1 || p > maxThreads {
		return nil, ErrNotBackup
	}
	head := file[:headerSize]
	gcm, err := newGCM(key(passphrase, head[len(magic)+2:len(magic)+2+saltSize], t, m, p))
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, head[headerSize-12:], file[headerSize:], head)
	if err != nil {
		return nil, ErrDamaged
	}
	return plain, nil
}

func newGCM(k []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
