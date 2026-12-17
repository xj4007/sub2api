package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newOpenAITextGuardTestCache(t *testing.T) service.OpenAITextRateLimitGuardCache {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store, ok := NewTempUnschedCache(client).(service.OpenAITextRateLimitGuardCache)
	require.True(t, ok)
	return store
}

func TestOpenAITextGuardCache_ConfigMissingReturnsEmpty(t *testing.T) {
	store := newOpenAITextGuardTestCache(t)

	raw, err := store.GetOpenAITextGuardConfig(context.Background())

	require.NoError(t, err)
	require.Equal(t, "", raw)
}

func TestOpenAITextGuardCache_SamplesAreOrderedTrimmedAndDecoded(t *testing.T) {
	store := newOpenAITextGuardTestCache(t)
	ctx := context.Background()
	base := int64(1_700_000_000_000)

	for i := 0; i < 6; i++ {
		sample := service.OpenAITextGuardSample{EventMs: base + int64(i)*1000, TTFTMs: 1000 + i}
		if i == 2 {
			sample.Cold = true
		}
		if i == 3 {
			sample.Bad = true
		}
		require.NoError(t, store.RecordOpenAITextGuardSample(ctx, 1102, "gpt-6.3-astra", sample, 600, 4, 900))
	}

	samples, err := store.ListOpenAITextGuardSamples(ctx, 1102, "gpt-6.3-astra", base, 0)
	require.NoError(t, err)
	require.Len(t, samples, 4, "maxSamples caps the ring")
	require.Equal(t, base+2000, samples[0].EventMs)
	require.True(t, samples[0].Cold)
	require.Equal(t, base+3000, samples[1].EventMs)
	require.True(t, samples[1].Bad)
	require.Equal(t, 1005, samples[3].TTFTMs)

	limited, err := store.ListOpenAITextGuardSamples(ctx, 1102, "gpt-6.3-astra", base, 2)
	require.NoError(t, err)
	require.Len(t, limited, 2)
	require.Equal(t, base+4000, limited[0].EventMs)

	since, err := store.ListOpenAITextGuardSamples(ctx, 1102, "gpt-6.3-astra", base+5000, 0)
	require.NoError(t, err)
	require.Len(t, since, 1)

	other, err := store.ListOpenAITextGuardSamples(ctx, 1098, "gpt-6.3-astra", base, 0)
	require.NoError(t, err)
	require.Empty(t, other, "samples are isolated per account")
}

func TestOpenAITextGuardCache_SamplesOutsideLookbackAreDropped(t *testing.T) {
	store := newOpenAITextGuardTestCache(t)
	ctx := context.Background()
	base := int64(1_700_000_000_000)

	require.NoError(t, store.RecordOpenAITextGuardSample(ctx, 1102, "m", service.OpenAITextGuardSample{EventMs: base, TTFTMs: 100}, 600, 16, 900))
	require.NoError(t, store.RecordOpenAITextGuardSample(ctx, 1102, "m", service.OpenAITextGuardSample{EventMs: base + 700_000, TTFTMs: 200}, 600, 16, 900))

	samples, err := store.ListOpenAITextGuardSamples(ctx, 1102, "m", 0, 0)
	require.NoError(t, err)
	require.Len(t, samples, 1)
	require.Equal(t, 200, samples[0].TTFTMs)
}

func TestOpenAITextGuardCache_PeersAndState(t *testing.T) {
	store := newOpenAITextGuardTestCache(t)
	ctx := context.Background()

	require.NoError(t, store.RegisterOpenAITextGuardPeer(ctx, "gpt-6.3-astra", 1102, 900))
	require.NoError(t, store.RegisterOpenAITextGuardPeer(ctx, "gpt-6.3-astra", 1098, 900))
	require.NoError(t, store.RegisterOpenAITextGuardPeer(ctx, "gpt-6.2-sol", 1045, 900))

	peers, err := store.ListOpenAITextGuardPeers(ctx, "gpt-6.3-astra", 10)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{1102, 1098}, peers)

	_, found, err := store.GetOpenAITextGuardState(ctx, 1102, "gpt-6.3-astra")
	require.NoError(t, err)
	require.False(t, found)

	state := service.OpenAITextGuardState{GuardMode: "live", Trips: 2, LastTripMs: 10, CooldownUntilMs: 20, HalfOpenUntilMs: 30, IgnoreBeforeMs: 5}
	require.NoError(t, store.SetOpenAITextGuardState(ctx, 1102, "gpt-6.3-astra", state, 600))

	loaded, found, err := store.GetOpenAITextGuardState(ctx, 1102, "gpt-6.3-astra")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, state, loaded)
}

func TestOpenAITextGuardCache_TrippedIsSetOnce(t *testing.T) {
	store := newOpenAITextGuardTestCache(t)
	ctx := context.Background()

	first, err := store.TrySetOpenAITextGuardTripped(ctx, 1102, "gpt-6.3-astra", 1000, 60)
	require.NoError(t, err)
	require.True(t, first)

	second, err := store.TrySetOpenAITextGuardTripped(ctx, 1102, "gpt-6.3-astra", 2000, 60)
	require.NoError(t, err)
	require.False(t, second)

	require.NoError(t, store.DeleteOpenAITextGuardTripped(ctx, 1102, "gpt-6.3-astra"))

	third, err := store.TrySetOpenAITextGuardTripped(ctx, 1102, "gpt-6.3-astra", 3000, 60)
	require.NoError(t, err)
	require.True(t, third)
}

func TestOpenAITextGuardCache_CooledSlotsAreCappedAndReleased(t *testing.T) {
	store := newOpenAITextGuardTestCache(t)
	ctx := context.Background()
	now := int64(1_000_000)

	slot, err := store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.3-astra", 1102, now+900_000, now, 2)
	require.NoError(t, err)
	require.Equal(t, 1, slot)

	slot, err = store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.3-astra", 1098, now+900_000, now, 2)
	require.NoError(t, err)
	require.Equal(t, 1, slot)

	slot, err = store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.3-astra", 1045, now+900_000, now, 2)
	require.NoError(t, err)
	require.Equal(t, 0, slot, "third concurrent cooldown is denied")

	slot, err = store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.3-astra", 1102, now+1_800_000, now, 2)
	require.NoError(t, err)
	require.Equal(t, 2, slot, "existing member only extends its own slot")

	require.NoError(t, store.ReleaseOpenAITextGuardCooledSlot(ctx, "gpt-6.3-astra", 1102))

	slot, err = store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.3-astra", 1045, now+900_000, now, 2)
	require.NoError(t, err)
	require.Equal(t, 1, slot, "released slot frees capacity")

	// Expired slots do not count.
	slot, err = store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.2-sol", 1, now+1000, now, 1)
	require.NoError(t, err)
	require.Equal(t, 1, slot)
	slot, err = store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.2-sol", 2, now+2000, now+5000, 1)
	require.NoError(t, err)
	require.Equal(t, 1, slot)
}

func TestOpenAITextGuardCache_ClearAccountRemovesAllState(t *testing.T) {
	store := newOpenAITextGuardTestCache(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	require.NoError(t, store.RecordOpenAITextGuardSample(ctx, 1102, "gpt-6.3-astra", service.OpenAITextGuardSample{EventMs: now, TTFTMs: 50_000}, 600, 16, 900))
	require.NoError(t, store.RegisterOpenAITextGuardPeer(ctx, "gpt-6.3-astra", 1102, 900))
	require.NoError(t, store.RegisterOpenAITextGuardAccountModel(ctx, 1102, "gpt-6.3-astra", 900))
	require.NoError(t, store.SetOpenAITextGuardState(ctx, 1102, "gpt-6.3-astra", service.OpenAITextGuardState{GuardMode: "live", Trips: 1}, 900))
	_, err := store.TrySetOpenAITextGuardTripped(ctx, 1102, "gpt-6.3-astra", now+900_000, 900)
	require.NoError(t, err)
	_, err = store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.3-astra", 1102, now+900_000, now, 2)
	require.NoError(t, err)

	tokens, err := store.ListOpenAITextGuardAccountModels(ctx, 1102)
	require.NoError(t, err)
	require.Len(t, tokens, 1)

	require.NoError(t, store.ClearOpenAITextGuardAccount(ctx, 1102, tokens))

	samples, err := store.ListOpenAITextGuardSamples(ctx, 1102, "gpt-6.3-astra", 0, 0)
	require.NoError(t, err)
	require.Empty(t, samples)
	_, found, err := store.GetOpenAITextGuardState(ctx, 1102, "gpt-6.3-astra")
	require.NoError(t, err)
	require.False(t, found)
	peers, err := store.ListOpenAITextGuardPeers(ctx, "gpt-6.3-astra", 10)
	require.NoError(t, err)
	require.Empty(t, peers)
	tokens, err = store.ListOpenAITextGuardAccountModels(ctx, 1102)
	require.NoError(t, err)
	require.Empty(t, tokens)
	slot, err := store.ReserveOpenAITextGuardCooledSlot(ctx, "gpt-6.3-astra", 1098, now+900_000, now, 1)
	require.NoError(t, err)
	require.Equal(t, 1, slot, "cooled slot was released")
}
