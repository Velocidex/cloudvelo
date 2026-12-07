package launcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Velocidex/ordereddict"
	"www.velocidex.com/golang/cloudvelo/config"
	"www.velocidex.com/golang/cloudvelo/filestore"
	cvelo_services "www.velocidex.com/golang/cloudvelo/services"
	config_proto "www.velocidex.com/golang/velociraptor/config/proto"
	"www.velocidex.com/golang/velociraptor/file_store"
	"www.velocidex.com/golang/velociraptor/file_store/api"
	"www.velocidex.com/golang/velociraptor/file_store/path_specs"
	"www.velocidex.com/golang/velociraptor/json"
	"www.velocidex.com/golang/velociraptor/logging"
	"www.velocidex.com/golang/velociraptor/paths"
	artifact_paths "www.velocidex.com/golang/velociraptor/paths/artifacts"
	"www.velocidex.com/golang/velociraptor/result_sets"
	"www.velocidex.com/golang/velociraptor/services"
	"www.velocidex.com/golang/velociraptor/utils"
)

func (self *FlowStorageManager) DeleteFlow(
	ctx context.Context,
	config_obj *config_proto.Config,
	client_id string, flow_id string,
	principal string,
	options services.DeleteFlowOptions) ([]*services.DeleteFlowResponse, error) {

	launcher, err := services.GetLauncher(config_obj)
	if err != nil {
		return nil, err
	}

	collection_details, err := launcher.GetFlowDetails(
		ctx, config_obj, services.GetFlowOptions{},
		client_id, flow_id)
	if err != nil {
		return nil, err
	}

	collection_context := collection_details.Context
	if collection_context == nil {
		return nil, nil
	}

	flow_path_manager := paths.NewFlowPathManager(client_id, flow_id)

	upload_metadata_path := flow_path_manager.UploadMetadata()
	r := &reporter{
		really_do_it: options.ReallyDoIt,
		ctx:          ctx,
		config_obj:   config_obj,
		flow_id:      flow_id,
		deleted:      make(map[string]bool),
		listed:       make(map[string]bool),
		skipped:      make(map[string]bool),
	}
	file_store_factory := file_store.GetFileStore(config_obj)
	reader, err := result_sets.NewResultSetReader(
		file_store_factory, flow_path_manager.UploadMetadata())
	if err == nil {
		for row := range reader.Rows(ctx) {
			vfs_path, pres := row.GetString("vfs_path")
			if pres {
				// vfs_path is the client's path, not where the upload is stored.
				vfs_pathspec := path_specs.NewUnsafeFilestorePath(
					utils.SplitComponents(vfs_path)...).
					SetType(api.PATH_TYPE_FILESTORE_ANY)

				r.delete_index("Upload", "vfs", "vfs_path", vfs_pathspec.AsClientPath())
			}

			components, _ := row.GetStrings("_Components")
			stored_path, ok := storedUploadPath(
				config_obj.OrgId, client_id, flow_id, components)
			if !ok {
				r.skip_upload(components, vfs_path)
				continue
			}

			err = r.delete_file(stored_path)
			if err != nil {
				return nil, err
			}
			r.list_file(stored_path)

			// Rows of server artifact uploads have no _Type, so every upload's
			// index is deleted, but only an idx row's is listed.
			index_path := stored_path.SetType(api.PATH_TYPE_FILESTORE_SPARSE_IDX)
			if s3KeyFits(config_obj.OrgId, index_path) {
				err = r.delete_file(index_path)
				if err != nil {
					return nil, err
				}

				upload_type, _ := row.GetString("_Type")
				if upload_type == "idx" {
					r.list_file(index_path)
				}
			}
		}
	}

	// Order results to facilitate deletion - container deletion
	// happens after we read its contents.
	r.delete_index("UploadMetadata", "transient", "vfs_path",
		upload_metadata_path.AsClientPath())

	// Remove all result sets from artifacts.
	for _, artifact_name := range collection_context.ArtifactsWithResults {
		path_manager, err := artifact_paths.NewArtifactPathManager(
			ctx, config_obj, client_id, flow_id, artifact_name)
		if err != nil {
			continue
		}

		result_path, err := path_manager.GetPathForWriting()
		if err != nil {
			continue
		}
		r.delete_index("Result", "transient", "vfs_path",
			result_path.AsClientPath())
	}

	r.delete_index("Log", "transient", "vfs_path",
		flow_path_manager.Log().AsClientPath())
	r.delete_index("CollectionContext", "transient", "session_id", flow_id)

	// All notebook and their cells
	notebook_id := fmt.Sprintf("N.%s-%s", flow_id, client_id)
	r.delete_index("Notebook", "persisted", "notebook_id", notebook_id)

	// Both the flow index and the flow cache still describe the deleted
	// flow. shouldRebuildIndex stops rebuilding once the last collection
	// document for the client is gone, so the index has to be rewritten
	// here, and the GetFlowDetails call above has already repopulated the
	// cache.
	if options.ReallyDoIt {
		err = self.buildIndex(ctx, config_obj, client_id)
		if err != nil {
			return nil, err
		}
		self.cache.Remove(client_id)
	}

	return r.responses, nil
}

// storedUploadPath validates the client-chosen components of a row and
// returns the upload's path if it is in this flow and S3 can delete it.
func storedUploadPath(
	org_id, client_id, flow_id string,
	components []string) (api.FSPathSpec, bool) {

	// clients/<client id>/collections/<flow id>/uploads/[<accessor>/]<name>.
	// Server artifacts may omit the accessor, and Go ingestion drops the
	// -O<org> suffix of the client id.
	if len(components) < 6 ||
		components[0] != "clients" ||
		(components[1] != client_id &&
			components[1] != utils.ClientIdFromSource(client_id)) ||
		components[2] != "collections" ||
		components[3] != flow_id ||
		components[4] != "uploads" {
		return nil, false
	}

	for _, component := range components {
		if component == "" || component == "." || component == ".." ||
			strings.Contains(component, "/") {
			return nil, false
		}
	}

	stored_path := path_specs.NewUnsafeFilestorePath(components...).
		SetType(api.PATH_TYPE_FILESTORE_ANY)
	if !s3KeyFits(org_id, stored_path) {
		return nil, false
	}

	return stored_path, true
}

func s3KeyFits(org_id string, path api.FSPathSpec) bool {
	for _, component := range path.Components() {
		// SanitizeString panics on a long component that needs escaping.
		if len(component) > maxS3KeyLength {
			return false
		}
	}

	return len(s3Key(org_id, path)) <= maxS3KeyLength
}

func s3Key(org_id string, path api.FSPathSpec) string {
	return filestore.PathspecToKey(
		&config.Config{Config: config_proto.Config{OrgId: org_id}}, path)
}

type reporter struct {
	ctx          context.Context
	responses    []*services.DeleteFlowResponse
	config_obj   *config_proto.Config
	flow_id      string
	really_do_it bool

	// Keyed on the S3 key, as different keys can be shown alike. Every
	// upload's index is deleted, but only some are listed.
	deleted map[string]bool
	listed  map[string]bool

	// Digests of the paths of skipped rows, which can be any length.
	skipped map[string]bool
}

const (
	maxS3KeyLength = 1024

	maxListedPathLength = maxS3KeyLength

	notDeletedMessage = "not deleted: upload components missing, " +
		"invalid or outside this flow"

	deletionQuery = `
{
  "query": {
     "bool": {
       "must": [
         {"match": {%q: %q}}
       ]
     }
  }
}
`
)

func (self *reporter) really_delete_with_query(type_, index, key, prefix, query string) {
	var error_message string

	err := cvelo_services.DeleteByQuery(self.ctx, self.config_obj.OrgId, index, query)
	if err != nil {
		error_message = err.Error()
	}

	self.responses = append(self.responses, &services.DeleteFlowResponse{
		Type: type_,
		Data: ordereddict.NewDict().
			Set("index", index).
			Set(key, prefix),
		Error: error_message,
	})
}

func (self *reporter) really_delete(type_, index, key, prefix string) {
	self.really_delete_with_query(type_, index, key, prefix, json.Format(deletionQuery, key, prefix))
}

func (self *reporter) delete_index(type_, index, key, prefix string) {
	if self.really_do_it {
		self.really_delete(type_, index, key, prefix)
		return
	}

	hits, _, err := cvelo_services.QueryElasticRaw(
		self.ctx, self.config_obj.OrgId, index,
		json.Format(deletionQuery, key, prefix))
	if err != nil {
		self.responses = append(self.responses, &services.DeleteFlowResponse{
			Type: type_,
			Data: ordereddict.NewDict().
				Set("index", index).
				Set(key, prefix),
			Error: err.Error(),
		})
		return
	}

	for _, hit := range hits {
		source := ordereddict.NewDict()
		source.UnmarshalJSON(hit)
		self.responses = append(self.responses, &services.DeleteFlowResponse{
			Type: type_,
			Data: source,
		})
	}
}

func (self *reporter) delete_file(pathspec api.FSPathSpec) error {
	key := s3Key(self.config_obj.OrgId, pathspec)
	if self.deleted[key] {
		return nil
	}

	path := pathspec.String()

	if self.really_do_it {
		logger := logging.GetLogger(self.config_obj, &logging.FrontendComponent)

		if pathspec.Type() != api.PATH_TYPE_FILESTORE_SPARSE_IDX {
			logger.Info("Deleting file %q", path)
		}

		err := file_store.GetFileStore(self.config_obj).Delete(pathspec)
		if err != nil {
			logger.Error("Failed to delete file %q: %v", path, err)
			return err
		}
	}

	self.deleted[key] = true
	return nil
}

func (self *reporter) list_file(pathspec api.FSPathSpec) {
	key := s3Key(self.config_obj.OrgId, pathspec)
	if self.listed[key] {
		return
	}
	self.listed[key] = true

	self.responses = append(self.responses, &services.DeleteFlowResponse{
		Type: "Upload",
		Data: ordereddict.NewDict().Set("VFSPath", pathspec.String()),
	})
}

func (self *reporter) skip_upload(components []string, vfs_path string) {
	path := vfs_path
	if len(components) > 0 {
		// Not JoinComponents, which leaves out the empty components.
		path = strings.Join(components, "/")
	}

	digest := sha256.Sum256([]byte(path))
	digest_hex := hex.EncodeToString(digest[:])
	if self.skipped[digest_hex] {
		return
	}
	self.skipped[digest_hex] = true

	path = elidePath(path)

	logger := logging.GetLogger(self.config_obj, &logging.FrontendComponent)
	logger.Info("Upload %q of flow %q %s", path, self.flow_id, notDeletedMessage)

	self.responses = append(self.responses, &services.DeleteFlowResponse{
		Type:  "Upload",
		Data:  ordereddict.NewDict().Set("VFSPath", path),
		Error: notDeletedMessage,
	})
}

func elidePath(path string) string {
	if len(path) <= maxListedPathLength {
		return path
	}

	end := maxListedPathLength
	for end > 0 && !utf8.RuneStart(path[end]) {
		end--
	}

	return path[:end] + " ..."
}
