# MySQL setup

AutoHoster needs MySQL 8.0 or newer (8.4 LTS recommended) on the same server. You do
these steps once per server, after filling in `.env`.

## 1. Create the database and accounts

```sh
./bin/autohoster accounts-sql | sudo mysql
```

`accounts-sql` reads `.env` and prints SQL that creates:

- the `autohoster` database,
- `autohoster_migrate`, which changes the schema (used only by `autohoster migrate`),
- `autohoster`, which the dashboard and executor use (data only).

Both accounts use the passwords from `.env` and `REQUIRE SSL` (unless
`AUTOHOSTER_DB_TLS=off`). The command won't print to the screen, because the output
contains the passwords. Running it again resets both passwords to the ones in `.env`.

If AutoHoster connects from another address than `127.0.0.1` (MySQL in Docker, or on
another machine), pass `--client-host` with the address MySQL sees, e.g.
`--client-host 192.168.1.20`, or `--client-host '%'` for any address.

## 2. Create the tables

```sh
./bin/autohoster migrate          # applies new migrations, then the runtime grants
./bin/autohoster migrate status   # lists every migration and whether it is applied
```

Run `migrate` again after every AutoHoster update. It is safe to run any time.

## 3. Make your account admin

Create the first invite link on the server and open it in your browser:

```sh
./bin/autohoster invite create --label "me"     # prints https://…/register?invite=…
```

Register with it (username, password, 2FA app), then:

```sh
sudo mysql -e "INSERT INTO autohoster.admins (user_id)
               SELECT id FROM autohoster.users WHERE username = 'your-name';"
```

To remove admin rights:

```sh
sudo mysql -e "DELETE FROM autohoster.admins
               WHERE user_id = (SELECT id FROM autohoster.users WHERE username = 'your-name');"
```

Lost your password or 2FA device? The dashboard can't reset admin accounts, but the
command line can (it needs shell access to the server):

```sh
./bin/autohoster reset create --username your-name   # prints https://…/reset?token=…
```

The account's password, 2FA and sessions stop working at once; the link (valid 24 h, or
`--expires 1h` … `168h`) sets them up again.

AutoHoster itself can only read the `admins` table, so admin rights are never granted
from the dashboard. See [`PLANNING.md` §7](../../PLANNING.md#7-data-model-mysql) for the
full list of privileges.
