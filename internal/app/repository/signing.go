package repository

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// Signer 是发布元数据的 OpenPGP 签名器。
// 私钥从配置指定的 ASCII-armored 文件加载，公钥在发布时导出到镜像目录。
type Signer struct {
	entity    *openpgp.Entity
	keyID     string
	keyName   string
	publicKey []byte
}

// LoadSigner 读取私钥并准备签名；口令用于解密加密私钥。
func LoadSigner(keyFile, passphrase, keyName string) (*Signer, error) {
	keyFile = strings.TrimSpace(keyFile)
	if keyFile == "" {
		return nil, errors.New("signing key file is empty")
	}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("read signing key: %w", err)
	}
	var entities openpgp.EntityList
	if bytes.Contains(data, []byte("-----BEGIN PGP")) {
		entities, err = openpgp.ReadArmoredKeyRing(bytes.NewReader(data))
	} else {
		entities, err = openpgp.ReadKeyRing(bytes.NewReader(data))
	}
	if err != nil {
		return nil, fmt.Errorf("parse signing key: %w", err)
	}
	if len(entities) == 0 {
		return nil, errors.New("signing key file contains no key")
	}
	entity := entities[0]
	if err := decryptPrivateKeys(entity, []byte(passphrase)); err != nil {
		return nil, err
	}
	if _, ok := entity.SigningKey(time.Now()); !ok {
		return nil, errors.New("signing key has no usable signing subkey")
	}
	publicKey, err := exportPublicKey(entity)
	if err != nil {
		return nil, err
	}
	name := sanitizeGPGName(keyName)
	return &Signer{
		entity:    entity,
		keyID:     fmt.Sprintf("%016X", entity.PrimaryKey.KeyId),
		keyName:   name,
		publicKey: publicKey,
	}, nil
}

// KeyID 返回主键 ID（十六进制）。
func (s *Signer) KeyID() string { return s.keyID }

// KeyName 返回清洗后的密钥名，用于 RPM-GPG-KEY-<name> 与 apt keyring 文件名。
func (s *Signer) KeyName() string { return s.keyName }

// PublicKey 返回 ASCII-armored 公钥。
func (s *Signer) PublicKey() []byte { return append([]byte(nil), s.publicKey...) }

// DetachSign 生成 ASCII-armored 分离签名（repomd.xml.asc / Release.gpg）。
func (s *Signer) DetachSign(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&buf, s.entity, bytes.NewReader(data), nil); err != nil {
		return nil, fmt.Errorf("detach sign: %w", err)
	}
	return buf.Bytes(), nil
}

// ClearSign 生成 clearsigned 文本（Debian InRelease）。
func (s *Signer) ClearSign(data []byte) ([]byte, error) {
	key, ok := s.entity.SigningKey(time.Now())
	if !ok || key.PrivateKey == nil {
		return nil, errors.New("signing key is unusable")
	}
	var buf bytes.Buffer
	writer, err := clearsign.Encode(&buf, key.PrivateKey, nil)
	if err != nil {
		return nil, fmt.Errorf("clear sign: %w", err)
	}
	if _, err := writer.Write(data); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("clear sign write: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("clear sign close: %w", err)
	}
	return buf.Bytes(), nil
}

func decryptPrivateKeys(entity *openpgp.Entity, passphrase []byte) error {
	decrypt := func(key *packet.PrivateKey) error {
		if key == nil || !key.Encrypted {
			return nil
		}
		if len(passphrase) == 0 {
			return errors.New("signing key is encrypted but no passphrase is configured")
		}
		if err := key.Decrypt(passphrase); err != nil {
			return fmt.Errorf("decrypt signing key: %w", err)
		}
		return nil
	}
	if err := decrypt(entity.PrivateKey); err != nil {
		return err
	}
	for i := range entity.Subkeys {
		if err := decrypt(entity.Subkeys[i].PrivateKey); err != nil {
			return err
		}
	}
	return nil
}

func exportPublicKey(entity *openpgp.Entity) ([]byte, error) {
	var buf bytes.Buffer
	writer, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		return nil, fmt.Errorf("armor public key: %w", err)
	}
	if err := entity.Serialize(writer); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("serialize public key: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close public key armor: %w", err)
	}
	return buf.Bytes(), nil
}

// sanitizeGPGName 只保留小写字母、数字与 '-'，避免文件名/配置注入。
func sanitizeGPGName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.':
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "manage-service"
	}
	return out
}
