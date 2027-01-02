# Signing the GitHub App JWT with an Azure Key Vault key

By default, the controller and the listener hold the private key of the GitHub App (`github_app_private_key`) and sign the app JWT themselves.

When `github_app_azure_key_vault_key` is set instead, the private key stays in Azure Key Vault (or Managed HSM) as a key. The controller and the listener build the JWT, send its SHA-256 digest to the vault's `sign` operation (RS256), and use the returned signature. They never read the private key, and an identity that is only allowed to sign cannot read it either.

## 1. Put the private key in the vault as a key

GitHub generates the private key of a GitHub App and lets you download it once as a PEM file. Import it as a key that can only sign, then delete the file:

```bash
az keyvault key import \
  --vault-name my-vault \
  --name github-app \
  --pem-file ./my-app.private-key.pem \
  --ops sign
```

- Keys in Azure Key Vault are not exportable unless they are created with `--exportable true` and a release policy. Do not set either.
- Add `--protection hsm` to keep the key in an HSM (Premium vault or Managed HSM).
- The key must be an RSA key. GitHub App keys are RSA 2048.

## 2. Allow the controller and the listener to sign

Both the controller pod and every listener pod sign JWTs, so both need an Azure identity that is allowed to sign with the key. No other operation is used, and no access to secrets is needed.

The permission depends on where the key is:

| | Azure Key Vault | Managed HSM |
|---|---|---|
| Access control | Azure RBAC | Managed HSM local RBAC |
| Data action | `Microsoft.KeyVault/vaults/keys/sign/action` | `Microsoft.KeyVault/managedHsm/keys/sign/action` |
| Built-in role that contains it | `Key Vault Crypto User` | `Managed HSM Crypto User` |

- Both built-in roles also allow other key operations. A custom role with only the sign action is enough.
- A Key Vault role does not apply to a Managed HSM. Assign the Managed HSM role with `az keyvault role assignment create --hsm-name <hsm> --scope /keys/<name> ...`.

The identity comes from the environment of the pod:

- With [Microsoft Entra Workload ID](https://learn.microsoft.com/azure/aks/workload-identity-overview), when `AZURE_FEDERATED_TOKEN_FILE` is set (the workload identity webhook sets it together with `AZURE_CLIENT_ID` and `AZURE_TENANT_ID`).
- Otherwise with a managed identity. Set `AZURE_CLIENT_ID` to select a user-assigned identity.

For workload identity, label the pods and annotate the service accounts of the controller and of the listener. For the listener, use the values of the `gha-runner-scale-set` chart:

```yaml
listenerTemplate:
  metadata:
    labels:
      azure.workload.identity/use: "true"
  spec:
    containers:
      - name: listener

resourceMeta:
  listenerServiceAccount:
    annotations:
      azure.workload.identity/client-id: "<client id of the identity>"
```

The listener runs in the namespace of the controller, under its own service account. Add a federated credential for that service account.

## 3. Configure the runner scale set

Set `github_app_azure_key_vault_key` in place of `github_app_private_key`. Setting both is an error.

```yaml
githubConfigSecret:
  github_app_id: "123456"
  github_app_installation_id: "654321"
  github_app_azure_key_vault_key: "https://my-vault.vault.azure.net/keys/github-app"
```

The value is the identifier of the key:

- `https://{vault}/keys/{name}` signs with the latest version of the key.
- `https://{vault}/keys/{name}/{version}` signs with that version.

The same key works in a pre-defined Kubernetes secret, and in the app configuration stored in a vault when `vaultConfig` is used.

## Proxy

Requests to the vault and to the Microsoft Entra token endpoint use the `proxy` of the runner scale set, like requests to GitHub. Without one, the proxy environment variables of the pod apply.

## Rotating the key

A GitHub App can have more than one private key at a time.

1. Generate a new private key for the GitHub App and import it as a new version of the same key.
2. With an identifier without a version, new JWTs are signed with the new version. With a pinned version, update the identifier.
3. Delete the old private key from the GitHub App, then disable the old version of the key.

## Troubleshooting

- `Forbidden` from the sign operation: the identity of the pod lacks `keys/sign/action` on the key. Check both the controller and the listener.
- `KeyNotFound`: the vault, the name or the version in the identifier is wrong.
- The sign operation is retried on throttling and on transient errors. When the vault cannot be reached, the controller and the listener cannot renew their credentials for the Actions service until it is back.
- The JWT is valid from one minute in the past for nine minutes. A pod clock that is several minutes off produces a JWT that GitHub rejects.
