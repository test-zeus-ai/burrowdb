package apis

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/pocketbase/pocketbase/tools/subscriptions"
)

type IRealtimeBridge interface {
	// App returns the current app instance.
	App() core.App

	// SelfChannelId returns the channel id of the current instance.
	SelfChannelId() string

	// SendViaBridge sends a message to a remote client via the bridge.
	SendViaBridge(channelId string, clientId string, message subscriptions.Message)
}

var _ IRealtimeBridge = (*RealtimeBridge)(nil)

// RealtimeBridge leverage PostgresSQL's LISTEN/NOTIFY feature to synchronize
// realtime information between different instances of the pocketbase server.
type RealtimeBridge struct {
	channelId string
	app       core.App

	outMu sync.Mutex
	out   map[string]*outboundQueue // target channel -> messages waiting for the next NOTIFY

	recvMu  sync.Mutex
	senders map[string]*bridgeSender // local client id -> bounded delivery queue
}

// RealtimeHeartbeatEvery and RealtimeChannelValidFor are how often a replica says it is alive and how long the others
// believe it. Variables so tests can shorten them.
//
// A replica that dies without saying so leaves its channel and clients in the shared tables until validFor lapses and
// the next heartbeat of any other replica deletes them; until then every write evaluates the rules of those ghost clients
// and notifies a channel nobody listens to. 5 s and 20 s bound that to about 25 s (it was 70 s at 30 s and 40 s) and cost
// one statement per replica per 5 s. validFor is four beats so one slow beat never declares a live replica dead; the
// slowest beat is bounded by pgbouncer's query_wait_timeout (15 s), which stays below it.
var (
	RealtimeHeartbeatEvery  = 5 * time.Second
	RealtimeChannelValidFor = 20 * time.Second
)

var RealtimeBridgeInstanceKey = "realtime_bridge_instance"

func bindRealtimeBridge(app core.App) {
	ctx, cancel := context.WithCancel(context.Background())
	bridge := &RealtimeBridge{
		channelId: genChannelId(),
		app:       app,
	}

	app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		bridge.mustCreateTables()
		go bridge.heartbeatLoop(ctx)
		go bridge.listenSharedBridgeChannelLoop(ctx)
		go bridge.listenBridgeMessagesLoop(ctx)

		// allow bridge instance to be accessible from via app.Store()
		app.Store().Set(RealtimeBridgeInstanceKey, bridge)

		return e.Next()
	})

	app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		cancel() // stopping all background goroutines
		// tell the other replicas right away instead of waiting for the heartbeat expiry (<= 40s)
		bridge.goOfflineGracefully()
		return e.Next()
	})

	// burrowDB: every committed collection or settings change, whatever made it (the API, a Go or JS hook,
	// a migration, a restore), tells the other replicas to reload their caches.
	collectionChanged := func(e *core.CollectionEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		resetIdleDBConnections(e.App)
		BroadcastClusterReload(e.App, "collection_updated")
		return nil
	}
	app.OnCollectionAfterCreateSuccess().BindFunc(collectionChanged)
	app.OnCollectionAfterUpdateSuccess().BindFunc(collectionChanged)
	app.OnCollectionAfterDeleteSuccess().BindFunc(collectionChanged)
	settingsChanged := func(e *core.ModelEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		if e.Model.PK() == "settings" {
			BroadcastClusterReload(e.App, "settings_updated")
		}
		return nil
	}
	app.OnModelAfterCreateSuccess("_params").BindFunc(settingsChanged)
	app.OnModelAfterUpdateSuccess("_params").BindFunc(settingsChanged)
}

// parseSubscriptionUpsert reads the subscription from a "subscription_upsert" payload: "<json>|" (an older replica appended
// "|<auth record json>", password hash and token key included, which is ignored: the record is read by reference).
// burrowDB: the subscription JSON may itself contain "|" (a raw SSE or REST client subscribing with an unencoded filter),
// so the payload is not split on "|": the first JSON value is decoded and the rest ignored.
func parseSubscriptionUpsert(messagePayload string) (ClientSubscription, error) {
	var subscription ClientSubscription
	err := json.NewDecoder(strings.NewReader(messagePayload)).Decode(&subscription)
	return subscription, err
}

// bridgedClientFor returns the broker's client for the subscription, registering a bridged client when there is none.
// A client of another type under the same id (it should not happen) is reported and skipped rather than panicking the
// listener goroutine.
func (t *RealtimeBridge) bridgedClientFor(subscription *ClientSubscription) (IBridgedClient, bool) {
	if c, err := t.app.SubscriptionsBroker().ClientById(subscription.ClientId); err == nil {
		client, ok := c.(IBridgedClient)
		if !ok {
			fmt.Fprintln(os.Stderr, "Realtime client is not a bridged client:", subscription.ClientId)
		}
		return client, ok
	}
	client := NewBridgedClient(t, subscription)
	t.app.SubscriptionsBroker().Register(client)
	return client, true
}

// resetIdleDBConnections drops pooled connections that may hold descriptions of the old table shape.
func resetIdleDBConnections(app core.App) {
	core.ResetIdleDBConnections(app)
}

// BroadcastClusterReload tells every replica (this one included) to reload a cache:
// kind is "collection_updated" or "settings_updated". Errors are logged, not returned: a missed
// reload is repaired by the next change or restart, and must not fail the write that caused it.
func BroadcastClusterReload(app core.App, kind string) {
	if !app.IsRealtimeBridgeEnabled() {
		return
	}
	if _, err := app.NonconcurrentDB().NewQuery(`SELECT pg_notify('shared_bridge_channel', {:msg})`).
		Bind(map[string]any{"msg": kind + "|empty-payload"}).Execute(); err != nil {
		app.Logger().Warn("cluster reload broadcast failed", "kind", kind, "error", err)
	}
}

// listenSharedBridgeChannelLoop listens to the shared bridge channel.
// It is a common communication channel between all pocketbase instances.
// Currently, it has two purposes:
// 1. Listen upsert, delete events in _realtimeClients table.
// 2. Listen collection_updated and settings_updated events.
func (t *RealtimeBridge) listenSharedBridgeChannelLoop(ctx context.Context) {
	loopOnNotification(ctx, t.app, "shared_bridge_channel", func(bool) {
		// When it connected to the stream, we need to reload all subscriptions
		// to make sure that we have the latest state.
		t.fullRefreshSubscriptions()

		// Our own clients may have been dropped from the shared tables while this replica could not hear (a heartbeat that
		// lapsed, a LISTEN that was down): say again who is connected here.
		t.announceLocalClients()

		// Reload collections and settings in case someone else updated them and
		// this instance somehow didn't get the changes.
		_ = t.app.ReloadCachedCollections()
		_ = t.app.ReloadSettings()
	}, func(notification *pgconn.Notification) {

		rawPayload, ok := t.resolveOverflow(notification.Payload)
		if !ok {
			return
		}
		messageType, messagePayload, ok := split2(rawPayload, "|")
		if !ok {
			fmt.Fprintln(os.Stderr, "Invalid notification payload:", notification.Payload)
			return
		}

		switch messageType {
		case "subscription_upsert":
			subscription, err := parseSubscriptionUpsert(messagePayload)
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error unmarshalling notification payload:", err)
				return
			}
			if subscription.UpdatedByChannelId == t.SelfChannelId() {
				// Since the notification is broadcast to all channels, we need to skip the
				// ones that are sent by the current channel.
				return
			}

			client, ok := t.bridgedClientFor(&subscription)
			if !ok {
				return
			}
			client.ReceiveChanges(&subscription, "")
		case "subscription_delete":
			clientId := messagePayload
			t.app.SubscriptionsBroker().Unregister(clientId)
		case "subscription_channel_offline":
			channelId := messagePayload
			if channelId == t.SelfChannelId() {
				// Others judged this replica gone (its heartbeat lapsed) but it is here and hears it: its own clients stay
				// registered, and are announced again, since the others dropped them.
				go t.announceLocalClients()
				return
			}
			// unregister all remote clients in that channel
			for _, c := range t.app.SubscriptionsBroker().Clients() {
				if syncClient, ok := c.(IBridgedClient); ok && syncClient.ClientSubscription().ChannelId == channelId {
					t.app.SubscriptionsBroker().Unregister(syncClient.Id())
				}
			}
		case "collection_updated":
			resetIdleDBConnections(t.app)
			_ = t.app.ReloadCachedCollections()
		case "settings_updated":
			_ = t.app.ReloadSettings()
		default:
			fmt.Fprintln(os.Stderr, "Unknown change type:", messageType)
		}
	})
}

// SendViaBridge queues a message for a client homed on another replica. Messages for one channel are sent together: a
// notification is a transaction whose commit Postgres serializes cluster-wide, so one per message and subscriber (a tenant
// with a few hundred open tabs and a busy run) would be thousands of serialized commits per second.
func (t *RealtimeBridge) SendViaBridge(channelId string, clientId string, message subscriptions.Message) {
	if channelId == t.SelfChannelId() {
		fmt.Fprintln(os.Stderr, "Cannot send bridged message to self channel:", channelId)
		return
	}
	t.enqueueOutbound(channelId, bridgeItem{Client: clientId, Name: message.Name, Data: string(message.Data)})
}

const notifyMaxInlineBytes = 7000
const overflowPrefix = "@ovf:"

// notify sends payload over pg_notify, parking it in _realtimeOverflow when too large.
func (t *RealtimeBridge) notify(channel, payload string) error {
	if len(payload) <= notifyMaxInlineBytes {
		_, err := t.app.DB().NewQuery(`SELECT pg_notify({:channel}, {:payload})`).
			Bind(dbx.Params{"channel": channel, "payload": payload}).Execute()
		return err
	}
	id := security.RandomString(20)
	_, err := t.app.DB().NewQuery(`
		WITH ovf AS (INSERT INTO "_realtimeOverflow" ("id", "payload") VALUES ({:id}, {:payload}) RETURNING "id")
		SELECT pg_notify({:channel}, {:ref}) FROM ovf
	`).Bind(dbx.Params{"id": id, "payload": payload, "channel": channel, "ref": overflowPrefix + id}).Execute()
	return err
}

// resolveOverflow returns the real payload for an overflow reference (or the payload as is).
func (t *RealtimeBridge) resolveOverflow(payload string) (string, bool) {
	if !strings.HasPrefix(payload, overflowPrefix) {
		return payload, true
	}
	var real string
	err := t.app.DB().NewQuery(`SELECT "payload" FROM "_realtimeOverflow" WHERE "id" = {:id}`).
		Bind(dbx.Params{"id": strings.TrimPrefix(payload, overflowPrefix)}).Row(&real)
	if err != nil {
		t.app.Logger().Error("Overflow payload not found", "error", err)
		return "", false
	}
	return real, true
}

func (b *RealtimeBridge) listenBridgeMessagesLoop(ctx context.Context) {
	loopOnNotification(ctx, b.app, b.SelfChannelId(), func(reconnected bool) {
		if reconnected {
			// burrowDB: messages other replicas sent to this replica while its LISTEN was down are gone (NOTIFY is not
			// queued for a channel nobody listens on). Close the local SSE connections so the SDKs reconnect and refetch,
			// instead of leaving streams open that silently missed events.
			b.dropLocalClients()
		}
	}, func(notification *pgconn.Notification) {
		rawPayload, ok := b.resolveOverflow(notification.Payload)
		if !ok {
			return
		}
		if strings.HasPrefix(rawPayload, batchPrefix) {
			var items []bridgeItem
			if err := json.Unmarshal([]byte(strings.TrimPrefix(rawPayload, batchPrefix)), &items); err != nil {
				fmt.Fprintln(os.Stderr, "Invalid batch notification:", err)
				return
			}
			for _, item := range items {
				b.deliverBridged(item.Client, item.Name, item.Data)
			}
			return
		}
		clientId, messageName, messageData, ok := split3(rawPayload, "|")
		if !ok {
			fmt.Fprintln(os.Stderr, "Invalid notification payload")
			return
		}
		b.deliverBridged(clientId, messageName, messageData)
	})
}

// deliverBridged hands a message that arrived over the bridge to a client of this replica without blocking the listener.
func (b *RealtimeBridge) deliverBridged(clientId, messageName, messageData string) {
	c, err := b.app.SubscriptionsBroker().ClientById(clientId)
	if err != nil {
		// it may already have disconnected
		return
	}
	client, ok := c.(IBridgedClient)
	if !ok {
		return
	}
	// A message addressed to a remote copy came to the wrong channel.
	if client.IsRemoteClient() {
		return
	}
	b.enqueueDelivery(client, subscriptions.Message{Name: messageName, Data: []byte(messageData)})
}

var pgTypes = pgtype.NewMap()

// reload all remote realtime subscriptions
func (t *RealtimeBridge) fullRefreshSubscriptions() {
	rows, err := t.app.DB().NewQuery(`
		SELECT "clientId", "channelId", "subscriptions", "authCollectionRef", "authRecordRef", "updatedByChannelId"
		FROM "_realtimeClients"
		WHERE "channelId" != {:selfChannelId}
	`).Bind(dbx.Params{
		"selfChannelId": t.SelfChannelId(),
	}).Rows()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error loading subscriptions:", err)
		return
	}
	defer rows.Close() // no-op after the explicit Close below

	clientsToRemove := make(map[string]any)
	for _, c := range t.app.SubscriptionsBroker().Clients() {
		if client, ok := c.(IBridgedClient); ok && client.IsRemoteClient() {
			clientsToRemove[client.Id()] = nil
		}
	}

	var subscriptions []*ClientSubscription
	for rows.Next() {
		var subscription ClientSubscription
		err := rows.Scan(
			&subscription.ClientId,
			&subscription.ChannelId,
			pgTypes.SQLScanner(&subscription.Subscriptions),
			&subscription.AuthCollectionRef,
			&subscription.AuthRecordRef,
			&subscription.UpdatedByChannelId,
		)
		if err != nil {
			data := make(dbx.NullStringMap, 0)
			err := rows.ScanMap(data)
			fmt.Fprintln(os.Stderr, "Error scanning subscription:", err)
			continue
		}
		subscriptions = append(subscriptions, &subscription)
	}
	if err := rows.Err(); err != nil {
		// The list is incomplete: a client that is missing from it may still be connected.
		fmt.Fprintln(os.Stderr, "Error loading subscriptions:", err)
		clear(clientsToRemove)
	}
	// give the connection back before loading the auth records
	rows.Close()

	for chunk := range slices.Chunk(subscriptions, refreshChunkSize) {
		authRecords := t.loadAuthRecords(chunk)
		for _, subscription := range chunk {
			client, ok := t.bridgedClientFor(subscription)
			if !ok {
				continue
			}
			if c, ok := client.(*BridgedClient); ok {
				c.receiveChanges(subscription, "", authRecords[authRef{subscription.AuthCollectionRef, subscription.AuthRecordRef}])
			} else {
				client.ReceiveChanges(subscription, "")
			}
			delete(clientsToRemove, client.Id())
		}
	}
	for clientId := range clientsToRemove {
		t.app.SubscriptionsBroker().Unregister(clientId)
	}
}

// refreshChunkSize is how many remote clients a full refresh applies at a time. Their auth records are read just before.
const refreshChunkSize = 500

type authRef struct{ collection, record string }

// loadedAuth is the outcome of loading an auth record in a batch. The zero value means: not loaded, look it up.
type loadedAuth struct {
	record    *core.Record
	isMissing bool // its collection does not exist, so there is nothing to look up
}

// loadAuthRecords reads the auth records of the subscriptions with one query per auth collection. A record that is missing
// from the result (deleted, or the query failed) is left to receiveChanges, which looks it up on its own and reports it.
// When the collection does not exist, that would be one useless lookup and log line per client: it is reported here, once.
func (t *RealtimeBridge) loadAuthRecords(subscriptions []*ClientSubscription) map[authRef]loadedAuth {
	result := map[authRef]loadedAuth{}
	ids := map[string][]string{}
	for _, s := range subscriptions {
		ref := authRef{s.AuthCollectionRef, s.AuthRecordRef}
		if _, seen := result[ref]; seen || ref.collection == "" || ref.record == "" {
			continue
		}
		result[ref] = loadedAuth{}
		ids[ref.collection] = append(ids[ref.collection], ref.record)
	}
	for collection, recordIds := range ids {
		records, err := t.app.FindRecordsByIds(collection, recordIds)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error loading %d auth records of collection %q for bridged clients: %v\n", len(recordIds), collection, err)
			if errors.Is(err, sql.ErrNoRows) { // the collection; a query without rows is no error
				for _, id := range recordIds {
					result[authRef{collection, id}] = loadedAuth{isMissing: true}
				}
			}
			continue
		}
		for _, r := range records {
			result[authRef{collection, r.Id}] = loadedAuth{record: r}
		}
	}
	return result
}

func (t *RealtimeBridge) mustCreateTables() {
	var err error
	// several replicas booting at once can race on CREATE TABLE IF NOT EXISTS (pg_type unique violation): retry
	for attempt := 0; attempt < 5; attempt++ {
		_, err = t.app.DB().NewQuery(`
		CREATE TABLE IF NOT EXISTS "_realtimeChannels" (
			"channelId" TEXT PRIMARY KEY,
			"validUntil" TIMESTAMP NOT NULL
		);
		CREATE TABLE IF NOT EXISTS "_realtimeClients" (
			"clientId" TEXT NOT NULL PRIMARY KEY,
			"channelId" TEXT NOT NULL,
			"subscriptions" TEXT[] NOT NULL,
			"authCollectionRef" TEXT NOT NULL DEFAULT '',
			"authRecordRef" TEXT NOT NULL DEFAULT '',
			"updatedByChannelId" TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX IF NOT EXISTS "_realtimeClients_channelId_idx" ON "_realtimeClients" ("channelId");
		CREATE UNLOGGED TABLE IF NOT EXISTS "_realtimeOverflow" (
			"id" TEXT PRIMARY KEY,
			"payload" TEXT NOT NULL,
			"created" TIMESTAMP NOT NULL DEFAULT now()
		);
	`).Execute()
		if err == nil {
			return
		}
		time.Sleep(time.Duration(200*(attempt+1)) * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "Error creating realtime bridge tables:", err)
	os.Exit(1)
}

// heartbeatLoop periodically updates its status in the _realtimeChannels table
// to tell other pocketbase instances that it is still alive.
// It also helps to broadcast the subscription_channel_offline event to all pocketbase instances
// if any of them is offline.
func (t *RealtimeBridge) heartbeatLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "Stopping realtime sync heartbeat loop.")
			return
		default:
			db := t.app.DB() // kept for the whole beat: a restore can close the app's database at any moment
			if db == nil {
				// Stopped (the context ends the loop) or between two bootstraps (a restore): look again in a moment.
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
				continue
			}
			// The caller's own channel is never among the deleted ones (a lapsed row would be deleted and upserted by one
			// statement, whose winner is undefined), and the upsert reports whether it INSERTED: then another replica
			// removed this one's channel and clients while it could not heartbeat, and the clients are announced again.
			var inserted bool
			err := db.NewQuery(`
				WITH
					ins AS (
						INSERT INTO "_realtimeChannels" ("channelId", "validUntil")
						VALUES ({:channelId}, now() + ({:validFor} * interval '1 second'))
						ON CONFLICT ("channelId") DO UPDATE
						SET "validUntil" = EXCLUDED."validUntil"
						RETURNING (xmax = 0) AS inserted
					),
					deleted_channels AS (
						DELETE FROM "_realtimeChannels"
						WHERE "validUntil" < now() AND "channelId" <> {:channelId}
						RETURNING "channelId"
					),
					_ AS (
						DELETE FROM "_realtimeClients"
						WHERE "channelId" IN (SELECT "channelId" FROM deleted_channels)
					),
					notified AS (
						SELECT pg_notify('shared_bridge_channel', 'subscription_channel_offline|' || "channelId") FROM deleted_channels
					)
				SELECT (SELECT inserted FROM ins) AS inserted, (SELECT count(*) FROM notified) AS notified
			`).Bind(dbx.Params{
				"channelId": t.channelId,
				"validFor":  RealtimeChannelValidFor.Seconds(),
			}).Row(&inserted, new(int))
			if err != nil {
				fmt.Fprintln(os.Stderr, "Error sending heartbeat:", err)
				time.Sleep(time.Second * 1)
				continue
			}
			if inserted {
				t.announceLocalClients()
			}
			_, _ = db.NewQuery(`DELETE FROM "_realtimeOverflow" WHERE "created" < now() - interval '2 minutes'`).Execute()
			// Up to a sixth of the interval, so the replicas do not beat in step; none for the millisecond intervals of tests.
			jitter := time.Duration(0)
			if RealtimeHeartbeatEvery >= time.Second {
				jitter = time.Duration(rand.Int63n(int64(RealtimeHeartbeatEvery/6) + 1))
			}
			time.Sleep(RealtimeHeartbeatEvery - jitter)
		}
	}
}

// announceLocalClients writes every client connected to this replica to the shared table again and tells the others.
// dropLocalClients ends this replica's own realtime connections (the SSE handler returns when its client is discarded),
// so their SDKs reconnect and refetch what they may have missed.
func (t *RealtimeBridge) dropLocalClients() {
	n := 0
	for _, c := range t.app.SubscriptionsBroker().Clients() {
		if client, ok := c.(IBridgedClient); ok && client.IsRemoteClient() {
			continue
		}
		t.app.SubscriptionsBroker().Unregister(c.Id())
		n++
	}
	if n > 0 {
		t.app.Logger().Warn("realtime: the bridge LISTEN connection was lost; closed local connections so clients reconnect and refetch", "clients", n)
	}
}

func (t *RealtimeBridge) announceLocalClients() {
	for _, c := range t.app.SubscriptionsBroker().Clients() {
		if client, ok := c.(IBridgedClient); ok && !client.IsRemoteClient() && !client.IsDiscarded() {
			client.BroadcastChanges()
		}
	}
}

// goOfflineGracefully removes this replica's channel and clients and notifies the others.
func (t *RealtimeBridge) goOfflineGracefully() {
	if t.app.DB() == nil {
		return
	}
	_, err := t.app.DB().NewQuery(`
		WITH c AS (DELETE FROM "_realtimeClients" WHERE "channelId" = {:channelId}),
		     ch AS (DELETE FROM "_realtimeChannels" WHERE "channelId" = {:channelId} RETURNING "channelId")
		SELECT pg_notify('shared_bridge_channel', 'subscription_channel_offline|' || "channelId") FROM ch
	`).Bind(dbx.Params{"channelId": t.channelId}).Execute()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error announcing realtime shutdown:", err)
	}
}

func (t *RealtimeBridge) SelfChannelId() string {
	return t.channelId
}

func (t *RealtimeBridge) App() core.App {
	return t.app
}

// channelHostMax bounds the hostname part of a channel id. The id is a LISTEN channel name: PostgreSQL truncates
// identifiers to 63 bytes for LISTEN but pg_notify rejects names of 64 bytes or more, so a long hostname (a Kubernetes
// pod name reaches 63) would make every send to this replica fail.
const channelHostMax = 40

func genChannelId() string {
	hostname, _ := os.Hostname()
	randstr, _ := security.RandomStringByRegex(`[a-z0-9]{5}`)
	return channelIdFor(hostname, randstr)
}

// channelIdFor builds "c_<host>_<rand>": lowercase letters, digits and underscores only, at most 48 bytes.
func channelIdFor(hostname, randstr string) string {
	// Normalize to a valid Postgres identifier: only lowercase letters, numbers and underscores
	host := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A') // Convert to lowercase
		}
		return '_'
	}, hostname)
	if len(host) > channelHostMax {
		sum := sha256.Sum256([]byte(hostname))
		host = host[:channelHostMax-9] + "_" + hex.EncodeToString(sum[:4])
	}
	return "c_" + host + "_" + randstr
}

// listenLivenessEvery is how long a LISTEN connection waits for a notification before it is probed.
var listenLivenessEvery = 30 * time.Second

// loopOnNotification LISTENs on channel and hands every notification to handler, reconnecting after any error.
// afterListenFunc runs after each successful LISTEN; its argument is false the first time and true after a reconnect.
func loopOnNotification(ctx context.Context, app core.App, channel string, afterListenFunc func(reconnected bool), handler func(*pgconn.Notification)) {
	listened := false
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "Stopping PostgreSQL stream listener loop on channel:", channel)
			return
		default:
			err := runListenCommand(ctx, app, func(pgxConn *pgx.Conn) error {
				_, err := pgxConn.Exec(ctx, fmt.Sprintf("LISTEN %s", channel))
				if err != nil {
					return fmt.Errorf("error listening on channel %s: %w", channel, err)
				}

				if afterListenFunc != nil {
					afterListenFunc(listened)
				}
				listened = true

				for {
					// Wait in slices and probe the connection between them: on a half-open connection (a failover without a
					// reset, an idle NAT) WaitForNotification would never return and the loop would never reconnect.
					waitCtx, cancelWait := context.WithTimeout(ctx, listenLivenessEvery)
					notification, err := pgxConn.WaitForNotification(waitCtx)
					cancelWait()
					if err != nil {
						if ctx.Err() != nil {
							app.Logger().Info("Context was canceled, exiting the loop on channel", "channel", channel)
							return nil // context was canceled, exit the loop
						}
						if errors.Is(err, context.DeadlineExceeded) {
							pingCtx, cancelPing := context.WithTimeout(ctx, 10*time.Second)
							pingErr := pgxConn.Ping(pingCtx)
							cancelPing()
							if pingErr != nil {
								return fmt.Errorf("listen connection on channel %s failed its liveness probe: %w", channel, pingErr)
							}
							continue
						}
						return fmt.Errorf("error waiting for notification on channel %s: %w", channel, err)
					}
					handler(notification)
				}
			})
			if err != nil {
				app.Logger().Error("Error in PostgreSQL stream listener loop on channel", "channel", channel, "error", err)
				fmt.Fprintln(os.Stderr, "Error in PostgreSQL stream listener loop on channel", channel, ":", err)
				time.Sleep(time.Second * 1)
				continue
			}
		}
	}
}

// runListenCommand runs fn on a connection dedicated to LISTEN. When a direct DSN is configured
// (core.PostgresDirectDSNStoreKey, the pooler bypass) it opens its own connection, because LISTEN is
// session state that a transaction-mode pooler cannot carry. Otherwise it borrows a pool connection.
func runListenCommand(ctx context.Context, app core.App, fn func(*pgx.Conn) error) error {
	dsn, _ := app.Store().Get(core.PostgresDirectDSNStoreKey).(string)
	if dsn == "" {
		return runPgxCommand(ctx, app, fn)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("error parsing the direct LISTEN DSN: %w", err)
	}
	// TCP keepalives after 30 s idle, so a connection a failover or a NAT dropped silently is noticed in about a minute,
	// not after the system default of hours.
	dialer := &net.Dialer{KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 30 * time.Second, Interval: 10 * time.Second, Count: 3}}
	cfg.DialFunc = dialer.DialContext
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("error opening direct LISTEN connection: %w", err)
	}
	defer conn.Close(context.Background())
	return fn(conn)
}

// runPgxCommand aquires a connection from connection pool, runs the provided pgxFunc,
// and put the connection back to the pool.
// *dbx.DB -> *sql.DB -> *sql.Conn -> *pgx.Conn
func runPgxCommand(ctx context.Context, app core.App, pgxFunc func(*pgx.Conn) error) error {
	dbxDB, _ := app.NonconcurrentDB().(*dbx.DB)
	if dbxDB == nil {
		return fmt.Errorf("app.NonconcurrentDB() is not a *dbx.DB instance")
	}
	sqlDB := dbxDB.DB() // *sql.DB, a connection pool
	sqlConn, err := sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("error acquiring SQL connection: %w", err)
	}
	defer sqlConn.Close() // Put back to connection pool

	return sqlConn.Raw(func(driverConn any) error {
		stdlibConn, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("driverConn is not a *stdlib.Conn instance, are you using the pgx's database/sql driver?")
		}
		pgxConn := stdlibConn.Conn()
		return pgxFunc(pgxConn)
	})
}
