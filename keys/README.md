# Release keys

The public halves of the keys that sign releases and updates, for hosts to
trust. `ci.pub` signs in the release workflow, after an approval. `offline.pub`
is held outside GitHub. Either may endorse a fleet's own key; see
[Releasing](../docs/releasing.md#a-fleets-own-key).

| | SHA-256 |
|---|---|
| `ci.pub` | `62e5da90d38c5be431db4f814e0b0e6d186351e8bbe3e6e133d4229605a4a83b` |
| `offline.pub` | `fa73344aea60a09cd39c907cd3a62f3a06de5216782866b86ec5f59b44a6e417` |

`htc-fleet-packages.asc`, and after it `htc-fleet-packages-2.asc` and so on, are
the OpenPGP keys that sign the `htc-zygote` RPMs; the newest signs. Its signing
subkey is in the `release-signing` environment; the primary key is held outside
GitHub.

| | Fingerprint |
|---|---|
| `htc-fleet-packages.asc` | `D3122560DA52C1AA5B848791F07F324262825130` |
| its signing subkey | `F0290153591075533D41557A7CBF182F28345523` |
