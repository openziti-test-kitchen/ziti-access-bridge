# Browser SSH into an existing OpenZiti service

Use this mode when a browser should reach an SSH service as the person who
signed in to Cloudflare Access, not as the tunnel connector. The destination
needs an SSH server and an existing OpenZiti hosting path. It does **not**
need an HTTP server, WebSocket adapter, or ZAB installation.

## Why terminate the WebSocket here?

A conventional `ssh://` tunnel origin unwraps the stream before ZAB could
verify the Access assertion. An HTTP reverse proxy preserves the upgrade all
the way to the origin, but OpenSSH expects SSH bytes, not an HTTP handshake.
This mode ends the WebSocket at ZAB. It does not terminate SSH.

```mermaid
sequenceDiagram
    participant B as Browser / Access SSH renderer
    participant C as External cloudflared
    participant Z as ZAB (loopback)
    participant F as OpenZiti
    participant S as Existing SSH server
    B->>C: Admitted upgrade via Cloudflare Tunnel
    C->>Z: HTTP/1.1 upgrade with signed Access assertion
    Z->>Z: Match Host, verify JWT, acquire requester context
    Z->>F: Dial configured service as requester
    alt Service unavailable or Dial denied
        Z-->>C: HTTP error before upgrade
    else Authorized circuit
        F->>S: Hosting endpoint opens local TCP connection
        Z-->>C: 101 Switching Protocols
        S-->>F: SSH identification string
        F-->>Z: Raw SSH bytes
        Z-->>C: Binary WebSocket messages
        C-->>B: SSH stream through tunnel
        Note over B,S: SSH authentication remains independent
    end
```

The connector establishes its tunnel outbound. The diagram follows the
logical request, not the direction of tunnel establishment. Each upgrade
opens a fresh circuit, even if the requester SDK context is pooled. The
bridge identity still discovers controllers. It needs no Dial permission
for the SSH service. Do not grant it one as a fallback.

## Set up a dedicated instance

1. Verify that the provider can reach its existing SSH server. For example,
   a router on the SSH host can Bind `admin-ssh` with this `host.v1` config:

   ```json
   {"protocol":"tcp","address":"127.0.0.1","port":22}
   ```

   Reuse an existing raw SSH service if possible. Loopback here is relative
   to the **provider**, not ZAB. A separate hosting endpoint should use the
   server address it can already reach. Do not expose the SSH port publicly.
2. Follow the [enrollment and external JWT signer setup](../README.md).
   Use the same issuer, audience and identity claim on both sides. Map the
   claim to a unique non-admin identity. Grant only the intended user Dial,
   the provider Bind, and the necessary router policies. Check overlapping
   grants. A dedicated Access application and audience are recommended.
3. Configure Cloudflare Access for [browser-rendered SSH](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/non-http/browser-rendering/).
   The SSH server must already accept the chosen login method. For a
   passwordless certificate login it must trust the correct user CA and
   permit the requested principal. ZAB neither provisions that trust nor
   turns an Access JWT into an SSH certificate. Verify the SSH host key.
4. In the enrolled ZAB configuration, keep the identity and endpoint file.
   Use the following settings, replacing the examples. Remove
   `cloudflare.tunnelTokenFile`: the **external** connector owns the tunnel.

   ```yaml
   cloudflare:
     teamDomain: example.cloudflareaccess.com
     audTags: ["REPLACE_WITH_SSH_APPLICATION_AUDIENCE"]
   identityClaim: email
   browserSSH:
     hostname: ssh.example.org
     port: 8080
     service: admin-ssh
   ```

   This is an exclusive mode, not an additional HTTP route. Use a separate
   process, working directory, control socket and enrollment if an embedded
   HTTP bridge is also needed. Without `browserSSH`, the existing embedded
   tunnel and HTTP route resolution are unchanged.
5. Run `zab --config config.yml run`. In the external connector, map only
   `ssh.example.org` to **`http://127.0.0.1:8080`**. Keep the public Host,
   WebSocket upgrade and `Cf-Access-Jwt-Assertion` intact. Use HTTP/1.1 to
   the origin, not `ssh://`, `tcp://` or an HTTP/2-only origin. Return 404
   for unmatched hosts. For a locally managed connector the ingress is:

   ```yaml
   ingress:
     - hostname: ssh.example.org
       service: http://127.0.0.1:8080
     - service: http_status:404
   ```

   The connector and ZAB must share the same loopback namespace. In
   separate containers, `127.0.0.1` typically refers to different hosts.

## Trust and failure boundaries

- The listener accepts one exact hostname (optional `:443`). All paths on
  that host refer to the same configured service. There is no target in the
  request, no public listener and no direct TCP fallback. This mode does not
  use HTTP route configs, path rewriting or HTTP service discovery rules.
- Protect the entire hostname with Access. A Host check is not authorization.
  Use an audience dedicated to this application. Missing or invalid assertions
  fail before Dial. Origin, when present, must match the HTTPS public host.
- Only binary message bodies cross the circuit. HTTP headers, cookies, query
  parameters and the JWT are not written to the SSH socket. As with any raw
  stream, the operator must pin an actual SSH service: ZAB does not inspect or
  restrict commands, enforce a shell-only policy, or record sessions.
- A failed service lookup or Dial returns a generic 502 before HTTP 101.
  On a cache miss ZAB refreshes just the named service for this requester.
  This handles a restored grant without refreshing the entire service list.
  A refresh does not grant access. Repeated misses can generate controller
  requests; apply appropriate admission and rate limits at the edge.
- Closing either side closes the other. Cancellation closes upgraded sockets
  via the server context. JWT verification is per upgrade, not per keystroke.
  A stream holds a lease on the requester context. Idle eviction resumes
  after the last stream closes (default idle window: 30 minutes). A lease
  does not override the pool's newest JWT expiry plus grace, controller
  policy or circuit withdrawal. Shutdown drains handlers, including pending
  SDK authentication, before closing the pool. Expiring a
  token or certificate is not an established-session revocation test.

## Verify and roll back

Run `go test ./...`, `go vet ./...` and, with cgo, `go test -race ./...`.
The stream tests use a real WebSocket and an in-memory duplex connection;
they require no tunnel credentials or controller. They do not replace the
following integration checks in an isolated environment:

1. Confirm a wrong Host returns 404 and the correct Host without an assertion
   returns 401. Do not paste tokens into command lines or logs.
2. Sign in via the public HTTPS hostname. Run `whoami; hostname; tty`. Match
   the circuit on both routers and the accepted login in the SSH journal.
   Verify the hosting process connects directly to the SSH socket.
3. With independent management access and rollback ready, withdraw only the
   test user's Dial grant. Check the open session separately from a new tab.
   Keep Access admission unchanged. Confirm a denied Dial produces no new
   SSH connection. A generic browser error alone is insufficient evidence.
4. Restore the exact grant and open a fresh tab. Look for a new circuit and
   login without restarting ZAB. Verify unchanged bridge and Bind permissions.
5. For rollback, drain sessions, remove the dedicated hostname mapping and
   stop the SSH instance. Restore any previous mapping and configuration
   together. An embedded instance needs its tunnel credentials again. Do not
   remove a shared service, provider, authentication policy or SSH CA.
