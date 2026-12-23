<!--
SPDX-License-Identifier: MPL-2.0
This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.
-->


# Local Authelia OIDC stack

Development-only OpenID Connect provider used to exercise `auth.oidc` locally.

## First run

The TLS private key is **not** committed. Generate the self-signed certificate
before starting the stack. Run these commands from a full checkout on an
isolated Linux Docker host:

```sh
cd oidc/authelia
./gen-dev-tls.sh
docker compose config --quiet
docker compose up -d --build
```

## Credentials

`config/users_database.yml` ships default development users and must not be used
outside a local sandbox — change the password hashes (and the matching client
secret in `configuration.yml`) for any shared environment.
