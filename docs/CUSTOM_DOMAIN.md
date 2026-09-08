# Custom domains for the status page

Lantern has no domain setting. Serving the public status page at `status.example.com` is
a reverse-proxy job, and putting it in application state would only duplicate what the
proxy already does better.

What Lantern owns is the branding on that page: the name, logo and default accent, under
**Settings → General → Branding** or [`PUT /api/branding`](API.md). Those follow whatever
hostname you point at it.

## The proxy

Point the hostname at Lantern's port (`7654` by default) and forward the
original `Host` and protocol. Caddy:

```caddyfile
status.example.com {
    reverse_proxy localhost:7654 {
        header_up X-Forwarded-Proto {scheme}
    }
}
```

nginx:

```nginx
server {
    listen 443 ssl;
    server_name status.example.com;

    location / {
        proxy_pass http://127.0.0.1:7654;
        proxy_set_header Host              $host;
        proxy_set_header X-Forwarded-Proto $scheme;

        # WebSocket upgrade. Without these the live feed quietly falls back
        # to polling.
        proxy_http_version 1.1;
        proxy_set_header Upgrade    $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}
```

Traefik needs no special configuration beyond a router rule; it forwards
`Host` and sets `X-Forwarded-Proto` by default.

## Serving only the public page on that hostname

`/status` is the public status page and `/api/public/*` is the data behind it.
Everything else is the dashboard. To expose *only* the status page on a public
hostname, restrict the proxy to those paths and the static assets:

```caddyfile
status.example.com {
    @public path /status /api/public/* /favicon.svg /icon.svg /manifest.json
    reverse_proxy @public localhost:7654
    redir / /status
}
```

This is defence in depth, not the primary control. `/api/public/*` is anonymous anyway,
and every other route is gated once you set credentials under **Settings → Account &
Security**. Set them either way. A Lantern with no sign-in that's reachable from the
internet is an open dashboard, proxy rules or not.

## Things that change behind a proxy

- **`X-Forwarded-Proto` is required for HTTPS sessions.** Lantern marks the
  session cookie `Secure` only when the original request was HTTPS, which it
  learns from its own TLS connection or from this header. Omit it and sign-in
  works but the cookie is sent over plain HTTP too.

- **The login throttle and the audit log see the proxy** until you tell Lantern
  otherwise. Both key on the actual TCP peer, because `X-Forwarded-For` is a header any
  caller can set and believing it unconditionally would make the throttle pointless.
  Behind a proxy that means every sign-in attempt shares one bucket, and every audit row
  records the same address.

  Name your proxy and Lantern reads the forwarded chain instead:

  ```
  LANTERN_TRUSTED_PROXIES=172.16.0.0/12
  ```

  Comma-separated CIDRs or bare IPs, empty by default. Details in
  [Trusted proxies](CONFIG.md#trusted-proxies). Use the proxy's actual range, not
  `0.0.0.0/0`, or you're back to a forgeable throttle key.

- **WebSockets need a matching `Host`.** The handshake is accepted when the `Origin` host
  matches the request `Host`. Forward `Host` as above and it works. If your proxy
  rewrites `Host`, list the browser-visible origins:

  ```
  LANTERN_WS_ALLOWED_ORIGINS=https://status.example.com,https://dash.example.com
  ```

- **Embedding in another page** is blocked cross-origin by
  `frame-ancestors 'self'`. To embed the status page in a homepage app on a
  different origin, set `LANTERN_FRAME_ANCESTORS` to a space-separated CSP
  source list, e.g. `LANTERN_FRAME_ANCESTORS="'self' https://home.example.com"`.

- **A branding logo on another host works without extra config.** The CSP is
  `img-src 'self' data:` plus the origin of whatever `logo_url` you set, and nothing
  else, so the logo loads without opening the page to every image host on the internet.

- **Cross-origin API calls need `LANTERN_ALLOWED_ORIGINS`.** Only `/api/public/*`,
  `/api/badge/*` and `/metrics` answer any origin. If a page on another hostname calls
  the gated API, name that origin.

## Multiple hostnames

One Lantern serves as many hostnames as you like; nothing in it is bound to a domain. The
branding is global though, so every hostname shows the same name and logo. Two
differently-branded status pages means two instances.
