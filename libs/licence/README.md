# licence

A self-hosted edition's licence file, shared by the products that sell one (Origine Private Cloud, Envelope private hosting): a payload (customer, edition, tier, seats, a reseller's customers, expiry) signed with Ed25519, which an install checks offline with the public keys built into its release. Moved here from Origine's `libs/licence` so both products share it; each keeps its own keys.

```go
var policy = licence.Policy{Product: "Envelope", Edition: "envelope-private", Tiers: []string{"standard", "enterprise", "reseller"}}

file, err := policy.Sign(l, privateKey)                 // or SignWith(ctx, l, signer)
l, err := policy.VerifyWith(file, builtInKeys)          // the release's keys, a list so they can rotate
state := l.At(time.Now())                               // valid, grace (30 days), readonly
```

## What each product keeps

- **Its policy**: the product's name (in the file's armour, `-----BEGIN ENVELOPE LICENCE-----`, and its comment line), the one edition its licences name, and its tiers. A licence of one product is refused by the other, even if one key signed both.
- **Its keys**: the public keys its releases build in (`ParsePublicKeys` reads a list; a key that doesn't parse fails at boot), any test-only key behind a build tag, and the private key it signs with. This package holds no key.
- **Rotation**: add the new public key in a release and keep the old one until every licence it signed has expired. `Trusted` wraps a signer so it signs only with a key the release trusts (`ErrUntrustedKey`).

## Fields

| Field | |
|---|---|
| `id`, `customer` | required |
| `edition` | the policy's edition |
| `tier` | one of the policy's tiers |
| `seats` | at least 1 |
| `customers` | a reseller install's customer organisations; 0 or absent sets no limit. Licences signed before the field existed still verify. |
| `issuedAt`, `expiresAt` | expiry after issue |

## Signers

| Signer | Key | Use |
|---|---|---|
| `KeySigner` | an Ed25519 private key in memory | a key the product keeps encrypted and opens to sign (Envelope), an offline spare key, tests |
| `transit.Signer` | OpenBao transit (scaffold `kms`), an ed25519 key that never leaves it | Origine's site; its own module (`libs/licence/transit`) so a product that doesn't use transit doesn't build against kms |
| `Trusted` | wraps any signer | refuses a signature no trusted key verifies |

`transit.PublicKeys(ctx, t)` reads a transit key's public halves by version, for building into a release.
