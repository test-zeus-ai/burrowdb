---
name: burrow-connect-app
description: Connect a web, mobile or server app to burrowDB with the official PocketBase SDKs (JavaScript, Dart) or plain REST - base URL, auth, realtime, files, CORS and what changes behind a load balancer. Use when the user wants their frontend or backend to talk to burrowDB, moves an app from PocketBase to burrowDB, or sees realtime or auth problems with several replicas.
---

# Connect an app to burrowDB

burrowDB serves the PocketBase API unchanged, so the PocketBase SDKs work as they are. Only the base
URL changes.

## Reference

The PocketBase docs describe the client side exactly: [Client-side SDKs](https://pocketbase.io/docs/client-side-sdks/),
[Authentication](https://pocketbase.io/docs/authentication/), [Records API](https://pocketbase.io/docs/api-records/),
[Realtime API](https://pocketbase.io/docs/api-realtime/), [Files](https://pocketbase.io/docs/files-handling/).
What differs on burrowDB, page by page:
[Using the PocketBase docs](https://test-zeus-ai.github.io/burrowdb/guide/pocketbase-docs/).

## Rules

- Read the URL from configuration (`PUBLIC_BURROW_URL`, `VITE_BURROW_URL`, ...); never hard-code a
  production URL or a token.
- Superuser tokens never go into frontend code. Frontends sign in as users of an auth collection.
- Access is controlled by collection API rules, not by hiding the URL. Check the rules
  (`burrow collections get NAME`) before exposing a collection.

## 1. Look first

```bash
ls package.json pubspec.yaml go.mod requirements*.txt 2>/dev/null
grep -rn "pocketbase" package.json pubspec.yaml 2>/dev/null
burrow status && burrow collections list -o table
```

## 2. JavaScript / TypeScript

```bash
npm install pocketbase
```

```ts
import PocketBase from "pocketbase";

export const pb = new PocketBase(import.meta.env.VITE_BURROW_URL);

await pb.collection("users").authWithPassword(email, password);
const page = await pb.collection("posts").getList(1, 20, { filter: 'published = true', sort: "-created" });
const unsubscribe = await pb.collection("posts").subscribe("*", (e) => console.log(e.action, e.record));
```

Server-side (Node, edge functions): create one client per request and do not share the auth store
between users.

## 3. Dart / Flutter

```bash
flutter pub add pocketbase
```

```dart
final pb = PocketBase(const String.fromEnvironment('BURROW_URL'));
```

## 4. Other languages

Plain REST: `POST /api/collections/users/auth-with-password`, then send the token in the
`Authorization` header. `burrow api GET /api/collections/posts/records -q perPage=5` shows any call.

## 5. Behind a load balancer

- Realtime: the SSE stream (`/api/realtime`) can land on one replica and the subscribe POST on
  another; burrowDB relays events across replicas through PostgreSQL, so no sticky sessions are
  needed. The proxy must not buffer `/api/realtime` and must allow long-lived responses
  (nginx: `proxy_buffering off; proxy_read_timeout 1h;`). The shipped compose edge and Helm chart do
  this.
- Files: with more than one replica, files must be on S3-compatible storage (`burrow doctor` checks).
  File URLs are the same as on PocketBase: `burrow files url COLLECTION ID FILE`.
- CORS and the app URL: set `BURROW_APP_URL` (or Helm `appURL`) to the public URL so mail links work.
- Clients get `503` with a retry hint for a short time while a replica drains or the database
  restarts; the SDKs surface it as an error, so retry idempotent reads.

## 6. Check

```bash
burrow records list posts --per-page 1
burrow realtime watch 'posts/*'     # in another terminal, then create a record from the app
```
