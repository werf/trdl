package pgp

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/hashicorp/vault/sdk/framework"
	"github.com/hashicorp/vault/sdk/logical"
	"github.com/samber/lo"

	"github.com/werf/trdl/server/pkg/util"
)

const (
	fieldNameTrustedPGPPublicKeyName = "name"
	fieldNameTrustedPGPPublicKeyData = "public_key"
)

func Paths() []*framework.Path {
	return []*framework.Path{
		{
			Pattern:         "configure/trusted_pgp_public_key/?",
			HelpSynopsis:    "Configure trusted PGP public keys",
			HelpDescription: "Configure trusted PGP public keys to check git repository commit signatures",
			Fields: map[string]*framework.FieldSchema{
				fieldNameTrustedPGPPublicKeyName: {
					Type:        framework.TypeNameString,
					Description: "Key name",
					Required:    true,
				},
				fieldNameTrustedPGPPublicKeyData: {
					Type:        framework.TypeString,
					Description: "Key data",
					Required:    true,
				},
			},
			Operations: map[logical.Operation]framework.OperationHandler{
				logical.CreateOperation: &framework.PathOperation{
					Description: "Add a trusted PGP public key",
					Callback:    pathConfigureTrustedPGPPublicKeyCreateOrUpdate,
				},
				logical.UpdateOperation: &framework.PathOperation{
					Description: "Add a trusted PGP public key",
					Callback:    pathConfigureTrustedPGPPublicKeyCreateOrUpdate,
				},
				logical.ReadOperation: &framework.PathOperation{
					Description: "Get the list of trusted PGP public keys",
					Callback:    pathConfigureTrustedPGPPublicKeyReadOrList,
				},
				logical.ListOperation: &framework.PathOperation{
					Description: "Get the list of trusted PGP public keys",
					Callback:    pathConfigureTrustedPGPPublicKeyReadOrList,
				},
			},
		},
		{
			Pattern:         "configure/trusted_pgp_public_key/" + framework.GenericNameRegex(fieldNameTrustedPGPPublicKeyName) + "$",
			HelpSynopsis:    "Read or delete the configured trusted PGP public key",
			HelpDescription: "Read or delete the configured trusted PGP public key",
			Fields: map[string]*framework.FieldSchema{
				fieldNameTrustedPGPPublicKeyName: {
					Type:        framework.TypeNameString,
					Description: "Key name",
					Required:    true,
				},
			},
			Operations: map[logical.Operation]framework.OperationHandler{
				logical.ReadOperation: &framework.PathOperation{
					Description: "Get the trusted PGP public key",
					Callback:    pathConfigureTrustedPGPPublicKeyRead,
				},
				logical.ListOperation: &framework.PathOperation{
					Description: "Get the trusted PGP public key",
					Callback:    pathConfigureTrustedPGPPublicKeyRead,
				},
				logical.DeleteOperation: &framework.PathOperation{
					Description: "Delete the trusted PGP public key",
					Callback:    pathConfigureTrustedPGPPublicKeyDelete,
				},
			},
		},
	}
}

func pathConfigureTrustedPGPPublicKeyCreateOrUpdate(ctx context.Context, req *logical.Request, fields *framework.FieldData) (*logical.Response, error) {
	if errResp := util.CheckRequiredFields(req, fields); errResp != nil {
		return errResp, nil
	}

	name := fields.Get(fieldNameTrustedPGPPublicKeyName).(string)
	key := fields.Get(fieldNameTrustedPGPPublicKeyData).(string)

	if err := IsValidGPGPublicKey(key); err != nil {
		return nil, err
	}

	if existingName, err := findTrustedPGPPublicKeyNameWithSameEntity(ctx, req.Storage, name, key); err != nil {
		return nil, fmt.Errorf("check whether pgp public key is already trusted: %w", err)
	} else if existingName != "" {
		return logical.ErrorResponse("PGP public key is already trusted under the name %q", existingName), nil
	}

	if err := req.Storage.Put(ctx, &logical.StorageEntry{
		Key:   trustedPGPPublicKeyStorageKey(name),
		Value: []byte(key),
	}); err != nil {
		return nil, fmt.Errorf("unable to put trusted pgp public key: %w", err)
	}

	return nil, nil
}

func pathConfigureTrustedPGPPublicKeyReadOrList(ctx context.Context, req *logical.Request, _ *framework.FieldData) (*logical.Response, error) {
	list, err := req.Storage.List(ctx, storageKeyPrefixTrustedPGPPublicKey)
	if err != nil {
		return nil, fmt.Errorf("unable to list %q in storage: %w", storageKeyPrefixTrustedPGPPublicKey, err)
	}

	return logical.ListResponse(list), nil
}

func pathConfigureTrustedPGPPublicKeyRead(ctx context.Context, req *logical.Request, fields *framework.FieldData) (*logical.Response, error) {
	name := fields.Get(fieldNameTrustedPGPPublicKeyName).(string)

	e, err := req.Storage.Get(ctx, trustedPGPPublicKeyStorageKey(name))
	if err != nil {
		return nil, err
	}

	if e == nil {
		return logical.ErrorResponse("PGP public key %q not found in storage", name), nil
	}

	return &logical.Response{
		Data: map[string]interface{}{
			"name":       name,
			"public_key": string(e.Value),
		},
	}, nil
}

func pathConfigureTrustedPGPPublicKeyDelete(ctx context.Context, req *logical.Request, fields *framework.FieldData) (*logical.Response, error) {
	name := fields.Get(fieldNameTrustedPGPPublicKeyName).(string)
	if err := req.Storage.Delete(ctx, trustedPGPPublicKeyStorageKey(name)); err != nil {
		return nil, err
	}

	return nil, nil
}

func findTrustedPGPPublicKeyNameWithSameEntity(ctx context.Context, storage logical.Storage, name, key string) (string, error) {
	keyring, err := openpgp.ReadArmoredKeyRing(strings.NewReader(key))
	if err != nil {
		return "", fmt.Errorf("read pgp public key: %w", err)
	}

	currentKeyring, err := getTrustedPGPPublicKeyring(ctx, storage, name)
	if err != nil {
		return "", err
	}

	// Keys already trusted under this name are not new aliases, so rewriting an entry unchanged keeps working
	// even if a duplicate of it was stored before duplicates were rejected or another entry cannot be read.
	newEntities := lo.Reject(keyring, func(entity *openpgp.Entity, _ int) bool {
		return keyringContainsEntity(currentKeyring, entity)
	})
	if len(newEntities) == 0 {
		return "", nil
	}

	existingNames, err := storage.List(ctx, storageKeyPrefixTrustedPGPPublicKey)
	if err != nil {
		return "", fmt.Errorf("list %q in storage: %w", storageKeyPrefixTrustedPGPPublicKey, err)
	}

	for _, existingName := range existingNames {
		if existingName == name {
			continue
		}

		existingKeyring, err := getTrustedPGPPublicKeyring(ctx, storage, existingName)
		if err != nil {
			return "", err
		}

		if lo.ContainsBy(newEntities, func(entity *openpgp.Entity) bool { return keyringContainsEntity(existingKeyring, entity) }) {
			return existingName, nil
		}
	}

	return "", nil
}

func getTrustedPGPPublicKeyring(ctx context.Context, storage logical.Storage, name string) (openpgp.EntityList, error) {
	e, err := storage.Get(ctx, trustedPGPPublicKeyStorageKey(name))
	if err != nil {
		return nil, fmt.Errorf("get trusted pgp public key %q from storage: %w", name, err)
	}

	if e == nil {
		return nil, nil
	}

	keyring, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(e.Value))
	if err != nil {
		return nil, fmt.Errorf("read trusted pgp public key %q: %w", name, err)
	}

	return keyring, nil
}

func keyringContainsEntity(keyring openpgp.EntityList, entity *openpgp.Entity) bool {
	return lo.ContainsBy(keyring, func(e *openpgp.Entity) bool {
		return bytes.Equal(e.PrimaryKey.Fingerprint, entity.PrimaryKey.Fingerprint)
	})
}

func IsValidGPGPublicKey(key string) error {
	reader := bytes.NewReader([]byte(key))

	entityList, err := openpgp.ReadArmoredKeyRing(reader)
	if err != nil {
		return fmt.Errorf("failed to parse key: %w", err)
	}

	if len(entityList) == 0 {
		return fmt.Errorf("no public key found in the input")
	}

	for _, entity := range entityList {
		if entity.PrimaryKey != nil {
			return nil
		}
	}

	return fmt.Errorf("no valid public key found")
}
