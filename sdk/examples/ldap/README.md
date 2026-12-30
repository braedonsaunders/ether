# LDAP and Active Directory sign-in

Viewers sign in with the password from your directory. The package supports
Active Directory, Samba, OpenLDAP, lldap, the authentik LDAP outpost, FreeIPA,
Kanidm, GLAuth and generic LDAP. It needs Ether 0.4.2 or later and no companion
service.

## Set up the directory connection

1. Choose the directory type. It fills in filters and field names; anything you
   enter yourself wins.
2. Enter one server address per line. Ether tries them in order until one
   answers. Use `ldaps://directory.example` for TLS from the start (port 636) or
   `ldap://directory.example` for StartTLS (port 389). Include a port if yours
   is different.
3. Approve each server name and port under **Approved addresses** in the plugin
   settings, for example `directory.example.com:636`. If a fully qualified name
   points to a private IP, enter the private IP with the same port as well. If
   Ether runs in Docker, the address needs to be reachable from inside the
   container.
4. If the server certificate comes from your own certificate authority, paste
   its PEM certificate into **Trusted certificate**. **Skip certificate checks
   (insecure)** allows a connection with an unverified certificate.
5. Enter a read-only search account and its password. It needs to read users,
   groups and their membership attributes. Active Directory also accepts a name
   such as `svc-ether@corp.example`. Leave the account blank to search
   anonymously. Ether saves the password as a secret.
6. Enter where to look for accounts, for example `ou=People,dc=example,dc=org`,
   and for groups if they are elsewhere.
7. Enter a **Test sign-in name**, save, and press **Test**. The result names the
   step that fails, or shows the person's groups and whether they may sign in.
8. Under **Viewers > Access**, add this provider and map at least one group.
   Without a mapping nobody can sign in through the directory.

An owner can link an existing viewer from **Viewers > People > Actions > Link to
directory account**.

## Groups and access

Ether grants access by the first matching group. The package reports the
account's directory groups and two of its own:

| Group | Who has it |
| --- | --- |
| `ldap:admin` | Members of a group under **Admin groups** |
| `ldap:member` | Everyone who may sign in |

For a simple setup, map `ldap:admin` with a console role first and then
`ldap:member` without one.

**Allowed groups** and **Admin groups** take one group per line, as a name or a
full directory name (DN). An empty allowed list lets every account in; admins
always pass. With Active Directory, OpenLDAP and generic LDAP, admin groups must
be full DNs, because anyone who can create a group elsewhere could reuse the
name.

In **Viewers > Access**, a directory group matches by its name, by its full DN
(in lower case, without spaces after the commas) or, when the package searches
for groups, by its UUID. A UUID keeps the mapping valid after a rename.

**Read groups from: No groups** skips groups entirely. Map `ldap:member` then.

## Directory types

| Type | Sign-in name | Permanent ID | Groups |
| --- | --- | --- | --- |
| Active Directory, Samba | `sAMAccountName` | `objectGUID` | group search |
| OpenLDAP | `uid` | `entryUUID` | group search |
| Generic | `uid` | `entryUUID` | `memberOf` |
| lldap | `uid` | `entryUUID` | `memberOf` |
| authentik | `cn` | `uid` | `memberOf` |
| FreeIPA | `uid` | `ipaUniqueID` | `memberOf` |
| Kanidm | `name` | `uuid` | `memberof` |
| GLAuth | `uid` | `uidNumber` | `memberOf` |

Keep the permanent ID setting the same after people have signed in.

With Active Directory and OpenLDAP, the sign-in name field always has to match
exactly, and the account filter narrows that down. With the other types, a
filter that contains `{username}` replaces this rule. A group filter may contain
`{dn}` or `{username}`; without them, the package adds the membership test.

- **lldap** and **authentik** don't support StartTLS. Use `ldaps://`, or
  `ldap://` with encryption set to **None** on a trusted network, such as a
  private Docker network.
- **Active Directory** follows nested groups with its transitive matching rule
  and includes the primary group if it is under the group search base.
- **OpenLDAP** finds groups by `member`, `uniqueMember`, `memberUid` and
  `memberOf`, and follows nested groups up to 12 levels and 256 groups.
- **Kanidm** needs `ldaps://`. Bind as `dn=token` with the API token of a
  service account in `idm_people_pii_read`. People need a POSIX password, and
  the domain needs `ldap_allow_unix_pw_bind`.
- **GLAuth**: never give a deleted person's `uidNumber` to someone else. They
  would get the old viewer.

## When access ends

Ether re-checks accounts when it issues or refreshes a session. A deleted or
disabled account, or one that left the allowed groups, loses access then, not
at the moment the directory changes. If the directory is unreachable, or the
search account can no longer see accounts or groups, the plugin answers
"unavailable" and nobody is signed out for it. Ether then lets existing
sessions continue for up to five minutes after their last successful check.

## Updating from version 1

Version 2 keeps the package ID and the version 1 settings, viewer links and group
mappings. Allowed and admin groups start empty, so access doesn't change.

## Limits

Ether shows people one message for every refused sign-in and discards what a
package logs during sign-in. Use **Test** to see the reason. It covers
everything except the password itself.

Ether allows 5 seconds to connect and 15 seconds for a sign-in. That leaves room
to skip one server that hangs. Servers that refuse the connection right away
cost no time.

## Development

Run from this folder:

```sh
ether plugin test .
npx tsx --test tests/ldap.test.ts
```

## License

AGPL-3.0-or-later, because the logic is ported from
[silo-plugin-auth-ldap](https://github.com/Silo-Server/silo-plugin-auth-ldap).
See `NOTICE`.
