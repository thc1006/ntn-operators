/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	ommCacheKeyDataKey = "key"
	ommCacheKeyBytes   = 32
	// ommCacheKeyRetry spaces out reads of a key Secret that failed, since restore asks for the
	// key on every cold reconcile.
	ommCacheKeyRetry = time.Minute
)

// The key Secret's create permission is a namespaced Role in the operator namespace
// (config/rbac/omm_cache_key_role.yaml); secrets get is cluster-wide already.

// OMMCacheKeyLoader supplies the HMAC key that authenticates the durable OMM cache (ADR 0014).
type OMMCacheKeyLoader interface {
	Load(ctx context.Context) ([]byte, error)
}

// SecretOMMCacheKey loads the key from a Secret in the operator namespace and creates that
// Secret with a random key when it does not exist. A loaded key is kept for the process
// lifetime, so a rotated Secret takes effect on restart.
type SecretOMMCacheKey struct {
	reader client.Reader
	writer client.Writer
	secret client.ObjectKey

	mu       sync.Mutex
	key      []byte
	err      error
	failedAt time.Time
}

// NewSecretOMMCacheKey reads with reader, which should be uncached, and creates with writer.
func NewSecretOMMCacheKey(reader client.Reader, writer client.Writer, secret client.ObjectKey) *SecretOMMCacheKey {
	return &SecretOMMCacheKey{reader: reader, writer: writer, secret: secret}
}

func (s *SecretOMMCacheKey) Load(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key != nil {
		return s.key, nil
	}
	if s.err != nil && time.Since(s.failedAt) < ommCacheKeyRetry {
		return nil, s.err
	}
	key, err := s.readOrCreate(ctx)
	if err != nil {
		err = fmt.Errorf("omm cache key Secret %s: %w", s.secret, err)
		if ctx.Err() == nil { // one reconcile's cancelled context says nothing about the Secret
			s.err, s.failedAt = err, time.Now()
		}
		return nil, err
	}
	s.key, s.err = key, nil
	return key, nil
}

func (s *SecretOMMCacheKey) readOrCreate(ctx context.Context) ([]byte, error) {
	sec := &corev1.Secret{}
	err := s.reader.Get(ctx, s.secret, sec)
	if apierrors.IsNotFound(err) {
		key := make([]byte, ommCacheKeyBytes)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		sec = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: s.secret.Namespace, Name: s.secret.Name},
			Data:       map[string][]byte{ommCacheKeyDataKey: key},
		}
		err = s.writer.Create(ctx, sec)
		if apierrors.IsAlreadyExists(err) { // another replica created it first
			err = s.reader.Get(ctx, s.secret, sec)
		}
	}
	if err != nil {
		return nil, err
	}
	key := sec.Data[ommCacheKeyDataKey]
	if len(key) < ommCacheKeyBytes {
		return nil, fmt.Errorf("data[%q] has %d bytes, want at least %d", ommCacheKeyDataKey, len(key), ommCacheKeyBytes)
	}
	return key, nil
}

// ommCacheMAC authenticates everything a restore reads from cm: its namespace and name, the
// payload, and every annotation restore or the fetcher uses. Fields are length-prefixed so
// no two field lists encode alike.
func ommCacheMAC(key []byte, cm *corev1.ConfigMap) string {
	m := hmac.New(sha256.New, key)
	fields := make([]string, 0, 4+len(ommCacheMACAnnotations))
	fields = append(fields, "omm-cache/v1", cm.Namespace, cm.Name, cm.Data[ommCacheDataKey])
	for _, k := range ommCacheMACAnnotations {
		fields = append(fields, cm.Annotations[k])
	}
	var n [8]byte
	for _, f := range fields {
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		m.Write(n[:])
		m.Write([]byte(f))
	}
	return hex.EncodeToString(m.Sum(nil))
}

var ommCacheMACAnnotations = []string{
	ommCacheAnnFetchKey, ommCacheAnnFetchedAt, ommCacheAnnDigest, ommCacheAnnUID,
	ommCacheAnnCount, ommCacheAnnETag, ommCacheAnnLastModified, ommCacheAnnSelection,
}

// ommCacheMACValid reports whether cm carries a MAC that key produced.
func ommCacheMACValid(key []byte, cm *corev1.ConfigMap) bool {
	got, err := hex.DecodeString(cm.Annotations[ommCacheAnnMAC])
	if err != nil {
		return false
	}
	want, _ := hex.DecodeString(ommCacheMAC(key, cm))
	return hmac.Equal(got, want)
}
