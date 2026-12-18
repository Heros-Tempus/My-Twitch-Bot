package pubsub

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"

	"github.com/joho/godotenv"
	amqp "github.com/rabbitmq/amqp091-go"
)

const aes256KeySize = 32

func buildAAD(exchange ExchangeName, key RoutingKey) []byte {
	return []byte(string(exchange) + "\x00" + string(key))
}

func EncryptGCM(plaintext, encKey, aad []byte) ([]byte, error) {
	if len(encKey) != aes256KeySize {
		return nil, fmt.Errorf("invalid encryption key length: got %d bytes, want %d", len(encKey), aes256KeySize)
	}

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create GCM cipher: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	out := make([]byte, len(nonce), len(nonce)+len(plaintext)+gcm.Overhead())
	copy(out, nonce)
	return gcm.Seal(out, nonce, plaintext, aad), nil
}

func DecryptGCM(payload, encKey, aad []byte) ([]byte, error) {
	if len(encKey) != aes256KeySize {
		return nil, fmt.Errorf("invalid encryption key length: got %d bytes, want %d", len(encKey), aes256KeySize)
	}

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create GCM cipher: %w", err)
	}

	nonceSize := gcm.NonceSize()
	if len(payload) < nonceSize {
		return nil, errors.New("encrypted payload shorter than nonce")
	}

	nonce, ciphertext := payload[:nonceSize], payload[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("decrypt GCM payload: %w", err)
	}

	return plaintext, nil
}
func DeclareAndBindQueue(ch *amqp.Channel, exchange ExchangeName, queueName QueueName, routingKey RoutingKey) error {
	table := make(amqp.Table)
	table["x-dead-letter-exchange"] = "twitch.dlx"
	_, err := ch.QueueDeclare(
		string(queueName),
		true,
		false,
		false,
		false,
		table,
	)
	if err != nil {
		return err
	}
	return ch.QueueBind(
		string(queueName),
		string(routingKey),
		string(exchange),
		false,
		nil,
	)
}

func DeclareAndBind(conn *amqp.Connection, exchange ExchangeName, queueName QueueName, key RoutingKey, queueType SimpleQueueType) (*amqp.Channel, amqp.Queue, error) {
	rabbitChan, err := conn.Channel()
	if err != nil {
		return nil, amqp.Queue{}, err
	}
	table := make(amqp.Table)
	table["x-dead-letter-exchange"] = "twitch.dlx"
	rabbitQueue, err := rabbitChan.QueueDeclare(
		string(queueName),
		queueType == SimpleQueueTypeDurable,
		queueType == SimpleQueueTypeTransient,
		queueType == SimpleQueueTypeTransient,
		false,
		table,
	)
	if err != nil {
		return nil, amqp.Queue{}, err
	}
	err = rabbitChan.QueueBind(
		rabbitQueue.Name,
		string(key),
		string(exchange),
		false,
		nil,
	)
	if err != nil {
		return nil, amqp.Queue{}, err
	}
	return rabbitChan, rabbitQueue, nil
}

func subscribe[T any](conn *amqp.Connection, exchange ExchangeName, queueName QueueName, key RoutingKey, simpleQueueType SimpleQueueType, handler func(T) AckType, unmarshaller func([]byte) (T, error),
) error {
	c, q, err := DeclareAndBind(conn, exchange, queueName, key, simpleQueueType)
	if err != nil {
		return fmt.Errorf("Could not declare and bind queue: %v", err)
	}
	err = c.Qos(10, 0, false)
	if err != nil {
		return fmt.Errorf("Could not set QoS: %v", err)
	}
	msgs, err := c.Consume(q.Name, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("Could not start consuming messages: %v", err)
	}
	go func() {
		for d := range msgs {
			var val T
			val, err := unmarshaller(d.Body)
			if err != nil {
				fmt.Printf("Failed to unmarshal message: %v\n", err)
				continue
			}
			ack := handler(val)
			switch ack {
			case AckTypeAck:
				d.Ack(false)
			case AckTypeNackRequeue:
				d.Nack(false, true)
			case AckTypeNackDiscard:
				d.Nack(false, false)
			}
		}
	}()
	return nil
}

func EncodeGob[T any](val T) ([]byte, error) {
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	err := enc.Encode(val)
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func DecodeGob[T any](data []byte, val *T) error {
	buf := bytes.NewBuffer(data)
	dec := gob.NewDecoder(buf)
	return dec.Decode(val)
}

func IsConnRefused(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		var sysErr *os.SyscallError
		if errors.As(opErr.Err, &sysErr) {
			return errors.Is(sysErr.Err, syscall.ECONNREFUSED)
		}
	}
	return false
}

func ParseEncryptionKey(raw string) ([]byte, error) {
	val := strings.TrimSpace(raw)
	if val == "" {
		return nil, errors.New("encryption key is empty")
	}

	if len(val) == 64 {
		key, err := hex.DecodeString(val)
		if err == nil && len(key) == aes256KeySize {
			return key, nil
		}
	}

	if decoded, err := base64.StdEncoding.DecodeString(val); err == nil && len(decoded) == aes256KeySize {
		return decoded, nil
	}

	if len(val) == aes256KeySize {
		return []byte(val), nil
	}

	return nil, fmt.Errorf("encryption key must decode to %d bytes (64 hex chars or base64)", aes256KeySize)
}

func ParseEncryptionKeyBytes(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("encryption key file is empty")
	}

	if len(raw) == aes256KeySize {
		out := make([]byte, aes256KeySize)
		copy(out, raw)
		return out, nil
	}

	trimmed := bytes.TrimSpace(raw)
	return ParseEncryptionKey(string(trimmed))
}

func LoadEncryptionKey() ([]byte, error) {
	if keyPath := strings.TrimSpace(os.Getenv("AES_KEY_FILE")); keyPath != "" {
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read AES_KEY_FILE %q: %w", keyPath, err)
		}
		return ParseEncryptionKeyBytes(raw)
	}

	_ = godotenv.Load(".env")
	if envKey := os.Getenv("ENC_KEY"); strings.TrimSpace(envKey) != "" {
		return ParseEncryptionKey(envKey)
	}

	return nil, errors.New("neither AES_KEY_FILE nor ENC_KEY is set")
}
