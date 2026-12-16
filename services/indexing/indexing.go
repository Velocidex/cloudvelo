package indexing

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Velocidex/ttlcache/v2"
	cvelo_api "www.velocidex.com/golang/cloudvelo/schema/api"
	"www.velocidex.com/golang/cloudvelo/services"
	cvelo_services "www.velocidex.com/golang/cloudvelo/services"
	api_proto "www.velocidex.com/golang/velociraptor/api/proto"
	config_proto "www.velocidex.com/golang/velociraptor/config/proto"
	"www.velocidex.com/golang/velociraptor/file_store/api"
	"www.velocidex.com/golang/velociraptor/json"
	"www.velocidex.com/golang/velociraptor/logging"
	"www.velocidex.com/golang/velociraptor/utils"
)

type ElasticIndexRecord struct {
	Term     string `json:"term"`
	ClientId string `json:"client_id"`
	DocType  string `json:"doc_type"`
}

type Indexer struct {
	config_obj *config_proto.Config
	ctx        context.Context

	// client_id: *cvelo_api.ClientRecord
	lru *ttlcache.Cache
}

func (self Indexer) SetIndex(client_id, term string) error {

	// This is problematic because there is no way to remove these
	// from persisted storage.
	return cvelo_services.SetElasticIndex(self.ctx,
		self.config_obj.OrgId,
		"persisted", cvelo_services.DocIdRandom,
		&ElasticIndexRecord{
			Term:     term,
			ClientId: client_id,
			DocType:  "index",
		})
}

// Clear a search term on a client
func (self Indexer) UnsetIndex(client_id, term string) error {
	return errors.New("Indexer.UnsetIndex Not implemented")
}

func (self Indexer) RebuildIndex(
	ctx context.Context,
	config_obj *config_proto.Config) error {
	return nil
}

func (self Indexer) getIndexRecords(
	ctx context.Context,
	config_obj *config_proto.Config,
	query string, output_chan chan *api_proto.IndexRecord) {
	hits, err := cvelo_services.QueryChan(ctx, config_obj, 1000,
		config_obj.OrgId, "persisted", query, "client_id")
	if err != nil {
		logger := logging.GetLogger(config_obj, &logging.FrontendComponent)
		logger.Error("getIndexRecords: %v", err)
		return
	}

	for hit := range hits {
		record := &api_proto.ClientMetadata{}
		err = json.Unmarshal(hit, record)
		if err == nil {
			select {
			case <-ctx.Done():
				return
			case output_chan <- &api_proto.IndexRecord{Entity: record.ClientId}:
			}
		}
	}
}

const searchlabel = `
{
 "query": {
   "bool": {
     "must": [
       %s, {"match": {
                "doc_type": "clients"
           }}]
   }
}
,"_source":{"includes":["client_id"]}
}
`

// Search the index for clients matching the term
func (self Indexer) SearchIndexWithPrefix(
	ctx context.Context,
	config_obj *config_proto.Config,
	prefix string) <-chan *api_proto.IndexRecord {
	output_chan := make(chan *api_proto.IndexRecord)

	go func() {
		defer close(output_chan)

		operator, term := splitIntoOperatorAndTerms(prefix)
		switch operator {
		case "all":
			query := `
{
 "query": {
   "bool": {
     "must": [
       {"match": {"doc_type": "clients"}},
       {"match": {"type": "main"}}]
   }
}
,"_source":{"includes":["client_id"]}
}`
			self.getIndexRecords(ctx, config_obj, query, output_chan)
			return

		case "label":
			terms := json.Format(fieldSearchQuery, "labels", term)
			query := json.Format(searchlabel, terms)
			self.getIndexRecords(ctx, config_obj, query, output_chan)
			return

		default:
		}
	}()
	return output_chan
}

func (self Indexer) SetSimpleIndex(
	config_obj *config_proto.Config,
	index_urn api.DSPathSpec,
	entity string,
	keywords []string) error {
	return errors.New("Indexer.SetSimpleIndex Not implemented")
}

func (self Indexer) UnsetSimpleIndex(
	config_obj *config_proto.Config,
	index_urn api.DSPathSpec,
	entity string,
	keywords []string) error {
	return errors.New("Indexer.UnsetSimpleIndex Not implemented")
}

func (self Indexer) CheckSimpleIndex(
	config_obj *config_proto.Config,
	index_urn api.DSPathSpec,
	entity string,
	keywords []string) error {
	return errors.New("Indexer.CheckSimpleIndex Not implemented")
}

func (self Indexer) FastGetApiClient(
	ctx context.Context,
	config_obj *config_proto.Config,
	client_id string) (*api_proto.ApiClient, error) {

	// First check if the client record is actually cached.
	record_any, err := self.lru.Get(client_id)
	if err == nil {
		record, ok := record_any.(*cvelo_api.ClientRecord)
		if ok {
			services.Count("FastGetApiClient (Cached)")
			return _makeApiClient(record), nil
		}
	}

	services.Count("FastGetApiClient")

	// Nope - get it the old way.
	records, err := cvelo_api.GetMultipleClients(
		ctx, config_obj, []string{client_id})
	if err != nil {
		return nil, err
	}

	if len(records) == 0 {
		return nil, utils.NotFoundError
	}

	self.lru.Set(client_id, records[0])

	return _makeApiClient(records[0]), nil
}

// Evict the cached client record so the next FastGetApiClient re-reads
// it from the index. Callers that write a client document directly must
// call this or reads stay stale until the TTL expires.
func (self Indexer) InvalidateCache(client_id string) {
	_ = self.lru.Remove(client_id)
}

func _makeApiClient(client_info *cvelo_api.ClientRecord) *api_proto.ApiClient {
	// Records indexed before the fqdn field existed have none until
	// the client next sends Server.Internal.ClientInfo.
	fqdn := client_info.Fqdn
	if fqdn == "" {
		fqdn = client_info.Hostname
	}
	return &api_proto.ApiClient{
		ClientId: client_info.ClientId,
		Labels:   client_info.Labels,
		AgentInformation: &api_proto.AgentInformation{
			BuildTime: client_info.BuildTime,
			Version:   client_info.ClientVersion,
			Name:      "Velociraptor",
		},
		OsInfo: &api_proto.Uname{
			System:       client_info.System,
			Hostname:     client_info.Hostname,
			Release:      client_info.Release,
			Machine:      client_info.Architecture,
			Fqdn:         fqdn,
			MacAddresses: client_info.MacAddresses,
		},
		FirstSeenAt:           client_info.FirstSeenAt / 1000,
		LastSeenAt:            client_info.Ping / 1000,
		LastHuntTimestamp:     client_info.LastHuntTimestamp,
		LastEventTableVersion: client_info.LastEventTableVersion,
		LastInterrogateFlowId: client_info.LastInterrogate,
	}
}

func NewIndexingService(ctx context.Context, wg *sync.WaitGroup,
	config_obj *config_proto.Config) (*Indexer, error) {

	lru := ttlcache.NewCache()
	lru.SetCacheSizeLimit(20000)
	lru.SkipTTLExtensionOnHit(true)
	lru.SetTTL(5 * time.Minute)

	go func() {
		<-ctx.Done()
		lru.Close()
	}()

	indexer := &Indexer{
		config_obj: config_obj,
		ctx:        ctx,
		lru:        lru,
	}

	return indexer, nil
}
