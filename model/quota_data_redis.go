package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
)

// One hash per partition. Only bounded control values are Lua numbers.
// Monetary amounts and token counts stay in Go's checked integer accumulator.
var quotaInitPartition = redis.NewScript(`
if redis.call('EXISTS',KEYS[1])==0 then
    redis.call('HSET',KEYS[1],'epoch',ARGV[1],'head',1,'tail',1,'pending',0,'bytes',0)
end
return 1`)

const quotaPartitionState = `
local k=KEYS[1]
local state=redis.call('HMGET',k,'epoch','head','tail','pending','bytes')
if state[1]~=ARGV[1] then return redis.error_reply('quota epoch mismatch') end
local head,tail,pending,bytes=tonumber(state[2]),tonumber(state[3]),tonumber(state[4]),tonumber(state[5])
if not head or head<1 or not tail or tail<head or not pending or pending<0 or not bytes or bytes<0 or tail>=9007199254740991 then
    return redis.error_reply('invalid quota partition')
end
`

var quotaReadBucket = redis.NewScript(quotaPartitionState + `
return {tail,redis.call('HGET',k,'b'..tail..':'..ARGV[2]) or ''}
`)

// The producer reads a bucket snapshot and supplies both the checked sum and
// the original event. A concurrent change stores just the unmerged delta in
// this batch. All state, including its pending ID, changes in ONE HSET.
var quotaAppend = redis.NewScript(quotaPartitionState + `
local id,hash,bucket,raw=ARGV[2],ARGV[3],ARGV[4],ARGV[5]
local seen=redis.call('HGET',k,'p'..id) or redis.call('GET',KEYS[2])
if seen then
    if seen~=hash then return -1 end
    return 0
end
local n=tonumber(redis.call('HGET',k,'n'..tail) or '0')
local size=tonumber(redis.call('HGET',k,'s'..tail) or '0')
if size+#raw>tonumber(ARGV[11]) and n>0 then
    tail=tail+1
    n,size=0,0
end
local clock=redis.call('TIME')
local now=tonumber(clock[1])*1000+math.floor(tonumber(clock[2])/1000)
local window=math.floor(now/tonumber(ARGV[15]))
local arrivals=0
if tonumber(redis.call('HGET',k,'window'))==window then
    arrivals=tonumber(redis.call('HGET',k,'arrivals'))
end
if pending>=tonumber(ARGV[12]) or bytes+#raw>tonumber(ARGV[13]) or tail-head>=tonumber(ARGV[14]) or arrivals>=tonumber(ARGV[16]) then
    return -2
end
local field='b'..tail..':'..bucket
local current=redis.call('HGET',k,field) or ''
local slot=id..'|'..hash..'|'..bucket..'|'
local args={'p'..id,hash,'pending',pending+1,'bytes',bytes+#raw,'window',window,'arrivals',arrivals+1}
if tonumber(ARGV[6])==tail and current==ARGV[7] then
    table.insert(args,field)
    table.insert(args,ARGV[8])
    slot=slot..'M'
    if ARGV[9]=='1' then slot=slot..raw end
else
    slot=slot..'D'..raw
end
local nextSeq=tail
if n+1>=tonumber(ARGV[10]) or size+#raw>=tonumber(ARGV[11]) then nextSeq=tail+1 end
if n==0 then
    table.insert(args,'since')
    table.insert(args,now)
end
redis.call('HSET',k,'tail',nextSeq,'n'..tail,n+1,'s'..tail,size+#raw,'e'..tail..':'..n,slot,unpack(args))
return 1
`)

// Capture an inclusive barrier. Empty polls never advance the sequence.
var quotaFreeze = redis.NewScript(quotaPartitionState + `
if redis.call('HEXISTS',k,'n'..tail)==1 then
    local clock=redis.call('TIME')
    local now=tonumber(clock[1])*1000+math.floor(tonumber(clock[2])/1000)
    if ARGV[2]=='1' or now-tonumber(redis.call('HGET',k,'since'))>=1000 then
        redis.call('HSET',k,'tail',tail+1)
        tail=tail+1
    end
end
return {head,tail-1}
`)

// A bounded snapshot of one immutable batch, including each folded bucket
// once. Never scan the whole partition, even when the SQL writer is behind.
var quotaReadBatch = redis.NewScript(quotaPartitionState + `
if head>=tail or head>tonumber(ARGV[2]) then return {} end
local n=tonumber(redis.call('HGET',k,'n'..head))
if not n or n<1 or n>tonumber(ARGV[3]) then return redis.error_reply('missing quota batch') end
local fields={}
local read={}
local ids={}
for i=0,n-1 do
    local slot=redis.call('HGET',k,'e'..head..':'..i)
    if not slot then return redis.error_reply('missing quota member') end
    local id,hash,bucket,kind=string.match(slot,'^([^|]+)|([^|]+)|([^|]+)|([MD])')
    if not id or ids[id] or redis.call('HGET',k,'p'..id)~=hash then
        return redis.error_reply('invalid quota member')
    end
    ids[id]=true
    table.insert(fields,slot)
    local folded=''
    if kind=='M' and not read[bucket] then
        folded=redis.call('HGET',k,'b'..head..':'..bucket)
        if not folded then return redis.error_reply('missing quota bucket') end
        read[bucket]=true
    end
    table.insert(fields,folded)
end
return {head,fields}
`)

// Retryable cleanup. Do not remove pending IDs until all expiring markers
// exist. Failed/ambiguous cleanup reuses the original deadline. A stale worker
// cannot remove any field of a later batch.
var quotaFinish = redis.NewScript(quotaPartitionState + `
local seq=tonumber(ARGV[2])
if seq<head then return 0 end
if seq~=head or head>=tail then return redis.error_reply('quota cleanup out of order') end
local n=tonumber(redis.call('HGET',k,'n'..head))
local size=tonumber(redis.call('HGET',k,'s'..head))
if not n or n~=#KEYS-1 or n>pending or not size or size>bytes then return redis.error_reply('invalid quota cleanup') end
local hashes={}
local fields={'n'..head,'s'..head,'until'..head}
for i=0,n-1 do
    local field='e'..head..':'..i
    local slot=redis.call('HGET',k,field)
    local id,hash,bucket=string.match(slot,'^([^|]+)|([^|]+)|([^|]+)|')
    if KEYS[i+2]~=k..':seen:'..id or redis.call('HGET',k,'p'..id)~=hash then
        return redis.error_reply('quota member changed')
    end
    table.insert(hashes,hash)
    table.insert(fields,field)
    table.insert(fields,'p'..id)
    table.insert(fields,'b'..head..':'..bucket)
end
local clock=redis.call('TIME')
local now=tonumber(clock[1])*1000+math.floor(tonumber(clock[2])/1000)
local deadline=redis.call('HGET',k,'until'..head)
if not deadline then
    deadline=now+tonumber(ARGV[3])
    redis.call('HSET',k,'until'..head,deadline)
end
if tonumber(deadline)>now then
    for i=1,n do redis.call('SET',KEYS[i+1],hashes[i],'PXAT',deadline) end
end
redis.call('HSET',k,'head',head+1,'pending',pending-n,'bytes',bytes-size)
redis.call('HDEL',k,unpack(fields))
return 1
`)

var errQuotaCapacity = errors.New("quota partition capacity reached")

// A folded value is private to Redis and never persisted as a raw request.
// Verify it both before reusing a snapshot and before committing to SQL.
func decodeQuotaBucket(raw, key string) (QuotaData, error) {
	var data QuotaData
	checksum, body, ok := strings.Cut(raw, ":")
	if !ok || checksum != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
		return data, errors.New("quota bucket checksum mismatch")
	}
	if err := common.UnmarshalJsonStr(body, &data); err != nil {
		return data, err
	}
	identity, err := data.bucketKey()
	if err != nil || identity != key {
		return data, errors.New("quota bucket identity mismatch")
	}
	data.BucketKey = key
	return data, nil
}

func (q *quotaRedisQueue) append(ctx context.Context, event QuotaDataEvent, raw []byte) error {
	key := q.key(quotaPartition(event.EventID))
	read, err := quotaReadBucket.Run(ctx, q.client, []string{key}, q.epoch, event.BucketKey).Slice()
	if err != nil {
		return err
	}
	previous := read[1].(string)
	next := event.Delta
	if previous != "" {
		next, err = decodeQuotaBucket(previous, event.BucketKey)
		if err != nil {
			return err
		}
		if next.identity() != event.Delta.identity() {
			return errors.New("quota bucket collision")
		}
		if err := next.accumulateChecked(event.Delta); err != nil {
			return err
		}
	}
	body, err := common.Marshal(next)
	if err != nil {
		return err
	}
	value := fmt.Sprintf("%x:%s", sha256.Sum256(body), body)
	collect := 0
	if common.AlertCollectionEnabled() {
		collect = 1
	}
	result, err := quotaAppend.Run(ctx, q.client, []string{key, key + ":seen:" + event.EventID},
		q.epoch, event.EventID, event.PayloadHash, event.BucketKey, raw, read[0], previous, value, collect,
		quotaDataBatchSize, quotaDataBatchBytes, q.maxEvents, q.maxBytes, q.maxBatches, quotaDataWindow.Milliseconds(), q.maxWindow).Int()
	if err != nil {
		return err
	}
	switch result {
	case -1:
		return fmt.Errorf("%w: event identity conflict", errInvalidQuotaDataEvent)
	case -2:
		return errQuotaCapacity
	}
	return nil
}

func (q *quotaRedisQueue) freeze(ctx context.Context, p int, force bool) (int64, int64, error) {
	state, err := quotaFreeze.Run(ctx, q.client, []string{q.key(p)}, q.epoch, force).Slice()
	if err != nil {
		return 0, 0, err
	}
	return state[0].(int64), state[1].(int64), nil
}

func (q *quotaRedisQueue) read(ctx context.Context, p int, through int64) (*frozenQuotaBatch, error) {
	result, err := quotaReadBatch.Run(ctx, q.client, []string{q.key(p)}, q.epoch, through, quotaDataBatchSize).Slice()
	if err != nil || len(result) == 0 {
		return nil, err
	}
	b := &frozenQuotaBatch{quotaBatch: newQuotaBatch(), partition: p, seq: result[0].(int64), epoch: q.epoch}
	digest := sha256.New()
	fmt.Fprintf(digest, "%s/%d/%d", b.epoch, p, b.seq)
	fields := result[1].([]any)
	var deltas []QuotaDataEvent
	for i := 0; i < len(fields); i += 2 {
		slot, folded := fields[i].(string), fields[i+1].(string)
		fmt.Fprintf(digest, "/%d:%s/%d:%s", len(slot), slot, len(folded), folded)
		parts := strings.SplitN(slot, "|", 4)
		if len(parts) != 4 || len(parts[3]) == 0 || len(parts[1]) != 64 || len(parts[2]) != 64 || quotaPartition(parts[0]) != p {
			return nil, errors.New("invalid quota member")
		}
		id, hash, key, data := parts[0], parts[1], parts[2], parts[3]
		b.ids = append(b.ids, id)
		if folded != "" {
			bucket, err := decodeQuotaBucket(folded, key)
			if err != nil {
				return nil, err
			}
			b.buckets[key] = bucket
		}
		if data[0] != 'M' && data[0] != 'D' {
			return nil, errors.New("invalid quota member type")
		}
		if data == "M" {
			continue
		}
		var event QuotaDataEvent
		if err := common.UnmarshalJsonStr(data[1:], &event); err != nil {
			return nil, err
		}
		if err := event.validate(); err != nil {
			return nil, err
		}
		if event.EventID != id || event.PayloadHash != hash || event.BucketKey != key {
			return nil, errors.New("quota member identity mismatch")
		}
		if data[0] == 'D' {
			deltas = append(deltas, event)
		}
		b.events = append(b.events, event)
	}
	for _, event := range deltas {
		if err := b.add(event.BucketKey, event.Delta); err != nil {
			return nil, err
		}
	}
	b.digest = fmt.Sprintf("%x", digest.Sum(nil))
	return b, nil
}

func (q *quotaRedisQueue) finish(ctx context.Context, b *frozenQuotaBatch) error {
	key := q.key(b.partition)
	keys := []string{key}
	for _, id := range b.ids {
		keys = append(keys, key+":seen:"+id)
	}
	return quotaFinish.Run(ctx, q.client, keys, b.epoch, b.seq, quotaDataWindow.Milliseconds()).Err()
}

func (q *quotaRedisQueue) drain(ctx context.Context, p int, force bool) error {
	head, last, err := q.freeze(ctx, p, force)
	if err != nil {
		return err
	}
	for head <= last {
		batch, err := q.read(ctx, p, last)
		if err != nil || batch == nil {
			return err
		}
		if err = batch.commit(ctx); err != nil {
			return err
		}
		if err = q.finish(ctx, batch); err != nil {
			return err
		}
		head = batch.seq + 1
	}
	return nil
}
