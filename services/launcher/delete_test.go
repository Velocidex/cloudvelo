package launcher_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Velocidex/ordereddict"
	"github.com/alecthomas/assert"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"www.velocidex.com/golang/cloudvelo/config"
	"www.velocidex.com/golang/cloudvelo/filestore"
	"www.velocidex.com/golang/cloudvelo/vql/uploads"
	config_proto "www.velocidex.com/golang/velociraptor/config/proto"
	"www.velocidex.com/golang/velociraptor/file_store"
	"www.velocidex.com/golang/velociraptor/file_store/api"
	"www.velocidex.com/golang/velociraptor/file_store/path_specs"
	"www.velocidex.com/golang/velociraptor/json"
	"www.velocidex.com/golang/velociraptor/logging"
	"www.velocidex.com/golang/velociraptor/paths"
	"www.velocidex.com/golang/velociraptor/result_sets"
	"www.velocidex.com/golang/velociraptor/services"
	"www.velocidex.com/golang/velociraptor/utils"
)

const notDeletedMessage = "not deleted: upload components missing, " +
	"invalid or outside this flow"

func (self *LauncherTestSuite) canaryKey() string {
	return "orgs/" + self.OrgId + "/canary-test/canary"
}

func (self *LauncherTestSuite) TestDeleteFlowDeletesUploads() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deleteuploads"
	flow_id := "F.deleteuploads"

	upload := self.newUpload(client_id, flow_id, "canary-test", "canary")
	notepad := self.newUpload(client_id, flow_id, "C:", "Windows", "notepad.exe")
	self.putObject(upload.key)
	self.putObject(notepad.key)
	self.putObject(self.canaryKey())

	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/canary-test/canary", upload.components),
		uploadRow(`C:\Windows\notepad.exe`, notepad.components))

	_, err := self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)

	self.assertObjectDeleted(upload.key)
	self.assertObjectDeleted(notepad.key)
	self.assertObjectKept(self.canaryKey())
}

// The sibling flow's id starts with this flow's id.
func (self *LauncherTestSuite) TestDeleteFlowKeepsUploadsOutsideFlow() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deleteoutside"
	flow_id := "F.deleteoutside"

	own := self.newUpload(client_id, flow_id, "own")
	sibling_flow := self.newUpload(client_id, flow_id+"sibling", "other")
	other_client := self.newUpload("C.otherclient", flow_id, "other")
	for _, upload := range []storedUpload{own, sibling_flow, other_client} {
		self.putObject(upload.key)
	}

	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/own", own.components),
		uploadRow("/other", sibling_flow.components),
		uploadRow("/other", other_client.components))

	_, err := self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)

	self.assertObjectDeleted(own.key)
	self.assertObjectKept(sibling_flow.key)
	self.assertObjectKept(other_client.key)
}

func (self *LauncherTestSuite) TestDeleteFlowKeepsObjectsThatAreNotUploads() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deletenotuploads"
	flow_id := "F.deletenotuploads"

	flow_dir := paths.NewFlowPathManager(client_id, flow_id).Path().Components()

	kept := []string{}
	rows := []*ordereddict.Dict{}
	for _, components := range [][]string{
		flow_dir,
		uploadsPath(client_id, flow_id),
		append(slices.Clone(flow_dir), "other", "auto", "name"),
	} {
		key := self.uploadServerKey(components)
		self.putObject(key)
		kept = append(kept, key)
		rows = append(rows, uploadRow("/not-an-upload", components))
	}

	upload := self.newUpload(client_id, flow_id, "upload")
	self.putObject(upload.key)
	rows = append(rows, uploadRow("/upload", upload.components))

	self.seedFlowWithUploads(config_obj, client_id, flow_id, rows...)

	_, err := self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)

	for _, key := range kept {
		self.assertObjectKept(key)
	}
	self.assertObjectDeleted(upload.key)
}

func (self *LauncherTestSuite) TestDeleteFlowSkipsHostileUploadComponents() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deletehostile"
	flow_id := "F.deletehostile"

	upload := self.newUpload(client_id, flow_id, "upload")
	self.putObject(upload.key)

	in_uploads := func(rest ...string) []string {
		return uploadsPath(client_id, flow_id, rest...)
	}
	changed := func(index int, component string) []string {
		components := slices.Clone(upload.components)
		components[index] = component
		return components
	}
	upload_name := upload.components[len(upload.components)-1]

	kept := []string{}
	hostile := [][]string{}

	// An object at the key of each of these rows shows that it is kept.
	for _, components := range [][]string{
		in_uploads("auto", "..", "..", "..", "..", "..", "..",
			"canary-test", "canary"),
		in_uploads("auto", "../../../../../../canary-test/canary"),
		in_uploads("../../../../../canary-test", "canary"),
		in_uploads("auto", ".", upload_name),

		changed(0, "other"),
		changed(2, "other"),
		uploadsPath(client_id+"-foo", flow_id, "auto", upload_name),
	} {
		key := self.filestoreKey(components)
		self.putObject(key)
		kept = append(kept, key)
		hostile = append(hostile, components)
	}

	hostile = append(hostile,
		// An empty component is left out when a path is shown.
		in_uploads("auto", "", upload_name),
		in_uploads("", upload_name),

		in_uploads(strings.Repeat("%", 400), upload_name))

	rows := []*ordereddict.Dict{}
	skipped := []string{}
	for _, components := range hostile {
		rows = append(rows, uploadRow("/hostile", components))
		skipped = append(skipped, strings.Join(components, "/"))
	}

	// The first two rows join to the same path.
	sort.Strings(skipped)
	skipped = slices.Compact(skipped)

	// Paths over 1024 bytes are cut, but not inside a character.
	prefix := strings.Join(in_uploads(), "/") + "/"
	room := 1024 - len(prefix)
	cut_percents := prefix + strings.Repeat("%", room) + " ..."
	long_paths := []struct {
		components []string
		listed     string
	}{{
		components: in_uploads(strings.Repeat("%", 1100), upload_name),
		listed:     cut_percents,
	}, {
		components: in_uploads(strings.Repeat("%", 1500), upload_name),
		listed:     cut_percents,
	}, {
		// The two bytes of the first é are the 1024th and the 1025th.
		components: in_uploads(
			strings.Repeat("a", room-1)+strings.Repeat("é", 600), upload_name),
		listed: prefix + strings.Repeat("a", room-1) + " ...",
	}, {
		// 1024 and 1025 bytes; the ".." is what skips them.
		components: in_uploads(strings.Repeat("a", room-3), ".."),
		listed:     prefix + strings.Repeat("a", room-3) + "/..",
	}, {
		components: in_uploads(strings.Repeat("a", room-2), ".."),
		listed:     prefix + strings.Repeat("a", room-2) + "/. ...",
	}}

	long_counts := map[string]int{}
	for _, long := range long_paths {
		rows = append(rows, uploadRow("/hostile", long.components))
		skipped = append(skipped, long.listed)
		long_counts[long.listed]++
	}
	sort.Strings(skipped)

	rows = append(rows, uploadRow("/upload", upload.components))
	self.seedFlowWithUploads(config_obj, client_id, flow_id, rows...)

	var responses []*services.DeleteFlowResponse
	logs := self.logged("info", notDeletedMessage, func() {
		var err error
		responses, err = self.deleteFlow(config_obj, client_id, flow_id, false)
		assert.NoError(self.T(), err)
	})
	assert.Equal(self.T(),
		[]string{upload.listed()}, self.listedUploads(responses))
	assert.Equal(self.T(), skipped, self.skippedUploads(responses))

	assert.Equal(self.T(), len(skipped), len(logs))
	for _, message := range logs {
		assert.True(self.T(), len(message) < 1200,
			"message of %d bytes is not bounded", len(message))
	}
	for path, count := range long_counts {
		with_path := 0
		for _, message := range logs {
			if strings.Contains(message, strconv.Quote(path)) {
				with_path++
			}
		}
		assert.Equal(self.T(), count, with_path,
			"messages with the path of %d bytes", len(path))
	}

	_, err := self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)

	for _, key := range kept {
		self.assertObjectKept(key)
	}
	self.assertObjectDeleted(upload.key)
}

func (self *LauncherTestSuite) TestDeleteFlowDeletesUploadsWithEscapedComponents() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deleteescaped"
	flow_id := "F.deleteescaped"

	keys := []string{}
	rows := []*ordereddict.Dict{}
	for _, name := range [][]string{
		{"auto", "C:", "100%.txt"},
		{"auto", strings.Repeat("%2E%2E%2F", 6) + "canary-test%2Fcanary"},
	} {
		components := uploadsPath(client_id, flow_id, name...)

		key := self.filestoreKey(components)
		self.putObject(key)
		keys = append(keys, key)
		rows = append(rows, uploadRow("/escaped", components))
	}
	self.seedFlowWithUploads(config_obj, client_id, flow_id, rows...)

	_, err := self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)

	for _, key := range keys {
		self.assertObjectDeleted(key)
	}
}

// Go ingestion stores the uploads of an org's client under the id
// without its -O<org> suffix, Java ingestion under the full id.
func (self *LauncherTestSuite) TestDeleteFlowDeletesUploadsOfOrgClient() {
	config_obj := self.ConfigObj.VeloConf()
	flow_id := "F.deleteorgclient"

	for _, tc := range []struct {
		name             string
		client_id        string
		stored_client_id string
	}{{
		name:             "go ingestion",
		client_id:        "C.orggoclient-O123",
		stored_client_id: "C.orggoclient",
	}, {
		name:             "java ingestion",
		client_id:        "C.orgjavaclient-O123",
		stored_client_id: "C.orgjavaclient-O123",
	}} {
		self.Run(tc.name, func() {
			upload := self.newUpload(tc.stored_client_id, flow_id, "upload")
			other_client := self.newUpload("C.orgotherclient", flow_id, "other")
			other_org := self.newUpload(
				utils.ClientIdFromSource(tc.client_id)+"-O999", flow_id, "other")
			self.putObject(upload.key)
			self.putObject(other_client.key)
			self.putObject(other_org.key)

			self.seedFlowWithUploads(config_obj, tc.client_id, flow_id,
				uploadRow("/other", other_client.components),
				uploadRow("/other", other_org.components),
				uploadRow("/upload", upload.components))

			_, err := self.deleteFlow(config_obj, tc.client_id, flow_id, true)
			assert.NoError(self.T(), err)

			self.assertObjectDeleted(upload.key)
			self.assertObjectKept(other_client.key)
			self.assertObjectKept(other_org.key)
		})
	}
}

func (self *LauncherTestSuite) TestDeleteFlowSkipsUploadRowsWithoutComponents() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deletenocomponents"
	flow_id := "F.deletenocomponents"

	self.putObject(self.canaryKey())

	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		ordereddict.NewDict().
			Set("vfs_path", "/canary-test/canary"),
		ordereddict.NewDict().
			Set("vfs_path", "/canary-test/canary").
			Set("_Components", []string{}))

	_, err := self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)

	self.assertObjectKept(self.canaryKey())
}

func (self *LauncherTestSuite) TestDeleteFlowListsUploadsThatAreNotDeleted() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deleteskipped"
	flow_id := "F.deleteskipped"

	upload := self.newUpload(client_id, flow_id, "upload")
	sibling_flow := self.newUpload(client_id, flow_id+"sibling", "sibling")
	hostile := uploadsPath(client_id, flow_id, "auto", "..", "..", "..", "..",
		"..", "..", "canary-test", "canary")
	self.putObject(upload.key)
	self.putObject(sibling_flow.key)

	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		ordereddict.NewDict().
			Set("vfs_path", "/no-components"),
		ordereddict.NewDict().
			Set("vfs_path", "/empty-components").
			Set("_Components", []string{}),
		uploadRow("/sibling", sibling_flow.components),
		uploadRow("/hostile", hostile),
		uploadRow("/upload", upload.components))

	skipped := []string{
		"/no-components",
		"/empty-components",
		strings.Join(sibling_flow.components, "/"),
		strings.Join(hostile, "/"),
	}
	sort.Strings(skipped)

	for _, really_do_it := range []bool{false, true} {
		var responses []*services.DeleteFlowResponse
		logs := self.logged("info", notDeletedMessage, func() {
			var err error
			responses, err = self.deleteFlow(
				config_obj, client_id, flow_id, really_do_it)
			assert.NoError(self.T(), err)
		})

		assert.Equal(self.T(),
			[]string{upload.listed()}, self.listedUploads(responses))
		assert.Equal(self.T(), skipped, self.skippedUploads(responses))

		assert.Equal(self.T(), len(skipped), len(logs))
		for _, path := range skipped {
			assert.Contains(self.T(), strings.Join(logs, "\n"), path)
		}
	}

	self.assertObjectDeleted(upload.key)
	self.assertObjectKept(sibling_flow.key)
}

func (self *LauncherTestSuite) TestDeleteFlowListsEachSkippedUploadOnce() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deleteskiponce"
	flow_id := "F.deleteskiponce"

	sibling_flow := self.newUpload(client_id, flow_id+"sibling", "sparse")
	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/sparse", sibling_flow.components),
		indexRow("/sparse", sibling_flow.components),
		ordereddict.NewDict().
			Set("vfs_path", "/no-components"),
		ordereddict.NewDict().
			Set("vfs_path", "/no-components"))

	skipped := []string{
		"/no-components",
		strings.Join(sibling_flow.components, "/"),
	}
	sort.Strings(skipped)

	for _, really_do_it := range []bool{false, true} {
		var responses []*services.DeleteFlowResponse
		logs := self.logged("info", notDeletedMessage, func() {
			var err error
			responses, err = self.deleteFlow(
				config_obj, client_id, flow_id, really_do_it)
			assert.NoError(self.T(), err)
		})

		assert.Equal(self.T(), skipped, self.skippedUploads(responses))
		assert.Equal(self.T(), len(skipped), len(logs))
	}
}

// A row without components is shown by its vfs_path, which a client
// can set to the path of another row's upload.
func (self *LauncherTestSuite) TestDeleteFlowListsSkippedPathOfListedUpload() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deleteskipsame"
	flow_id := "F.deleteskipsame"

	first := self.newUpload(client_id, flow_id, "first")
	second := self.newUpload(client_id, flow_id, "second")
	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		ordereddict.NewDict().
			Set("vfs_path", first.listed()),
		uploadRow("/first", first.components),
		uploadRow("/second", second.components),
		ordereddict.NewDict().
			Set("vfs_path", second.listed()))

	expected := []string{first.listed(), second.listed()}
	sort.Strings(expected)

	responses, err := self.deleteFlow(config_obj, client_id, flow_id, false)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))
	assert.Equal(self.T(), expected, self.skippedUploads(responses))
}

func (self *LauncherTestSuite) TestDeleteFlowLogsSkippedUploadQuoted() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deletequoted"
	flow_id := "F.deletequoted"

	hostile := uploadsPath(client_id, flow_id, "au\"to\nx", "..", "name")
	path := strings.Join(hostile, "/")
	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/hostile", hostile))

	var responses []*services.DeleteFlowResponse
	logs := self.logged("info", notDeletedMessage, func() {
		var err error
		responses, err = self.deleteFlow(config_obj, client_id, flow_id, false)
		assert.NoError(self.T(), err)
	})

	assert.Equal(self.T(), []string{path}, self.skippedUploads(responses))
	assert.Equal(self.T(), 1, len(logs))
	assert.Contains(self.T(), logs[0], strconv.Quote(path))
	assert.Contains(self.T(), logs[0], strconv.Quote(flow_id))
}

// Java ingestion may write only the index row of a sparse upload.
func (self *LauncherTestSuite) TestDeleteFlowDeletesSparseUploads() {
	config_obj := self.ConfigObj.VeloConf()
	flow_id := "F.deletesparse"

	for _, tc := range []struct {
		name      string
		client_id string
		rows      func(upload storedUpload) []*ordereddict.Dict
	}{{
		name:      "data and index rows",
		client_id: "C.sparsebothrows",
		rows: func(upload storedUpload) []*ordereddict.Dict {
			return []*ordereddict.Dict{
				uploadRow("/sparse", upload.components),
				indexRow("/sparse", upload.components),
			}
		},
	}, {
		name:      "index row only",
		client_id: "C.sparseindexrow",
		rows: func(upload storedUpload) []*ordereddict.Dict {
			return []*ordereddict.Dict{
				indexRow("/sparse", upload.components),
			}
		},
	}} {
		self.Run(tc.name, func() {
			upload := self.newUpload(tc.client_id, flow_id, "sparse")
			self.putObject(upload.key)
			self.putObject(upload.index_key)

			self.seedFlowWithUploads(config_obj, tc.client_id, flow_id,
				tc.rows(upload)...)

			_, err := self.deleteFlow(config_obj, tc.client_id, flow_id, true)
			assert.NoError(self.T(), err)

			self.assertObjectDeleted(upload.key)
			self.assertObjectDeleted(upload.index_key)
		})
	}
}

func (self *LauncherTestSuite) TestDeleteFlowDeletesServerUploadWithoutAccessorOrType() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "server"
	flow_id := "F.deleteservertype"

	stored_uploads := []storedUpload{}
	rows := []*ordereddict.Dict{}
	listed := []string{}
	for _, name := range [][]string{{"C:", "sparse.bin"}, {"sparse.bin"}} {
		upload := self.newFilestoreUpload(
			uploadsPath(client_id, flow_id, name...))
		self.putObject(upload.key)
		self.putObject(upload.index_key)

		stored_uploads = append(stored_uploads, upload)
		rows = append(rows, ordereddict.NewDict().
			Set("vfs_path", "/"+strings.Join(name, "/")).
			Set("_Components", upload.components))
		listed = append(listed, upload.listed())
	}
	sort.Strings(listed)

	self.seedFlowWithUploads(config_obj, client_id, flow_id, rows...)

	responses, err := self.deleteFlow(config_obj, client_id, flow_id, false)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), listed, self.listedUploads(responses))
	for _, upload := range stored_uploads {
		self.assertObjectKept(upload.key)
		self.assertObjectKept(upload.index_key)
	}

	_, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)

	for _, upload := range stored_uploads {
		self.assertObjectDeleted(upload.key)
		self.assertObjectDeleted(upload.index_key)
	}
}

// The index key of an upload at the 1024-byte limit would be too long,
// so it is neither deleted nor listed.
func (self *LauncherTestSuite) TestDeleteFlowDeletesUploadsUpToKeyLimit() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deletekeylimit"
	flow_id := "F.deletekeylimit"

	plain_at_limit, index_at_limit, over_limit :=
		self.newUploadsAroundKeyLimit(client_id, flow_id)
	self.putObject(plain_at_limit.key)
	self.putObject(index_at_limit.key)

	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/over", over_limit.components),
		uploadRow("/plain", plain_at_limit.components),
		indexRow("/index", index_at_limit.components))

	expected := []string{plain_at_limit.listed(), index_at_limit.listed()}
	sort.Strings(expected)

	responses, err := self.deleteFlow(config_obj, client_id, flow_id, false)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))

	responses, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))

	self.assertObjectDeleted(plain_at_limit.key)
	self.assertObjectDeleted(index_at_limit.key)
}

// LocalStack takes keys over 1024 bytes, so only a fake S3 shows an
// attempt to delete one.
func (self *LauncherTestSuite) TestDeleteFlowSendsNoDeleteOverKeyLimit() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deletekeylimitrequests"
	flow_id := "F.deletekeylimit"

	plain_at_limit, index_at_limit, over_limit :=
		self.newUploadsAroundKeyLimit(client_id, flow_id)
	fake_s3 := self.useFakeS3()

	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/over", over_limit.components),
		uploadRow("/plain", plain_at_limit.components),
		indexRow("/index", index_at_limit.components))

	expected := []string{plain_at_limit.listed(), index_at_limit.listed()}
	sort.Strings(expected)

	responses, err := self.deleteFlow(config_obj, client_id, flow_id, false)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))

	responses, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))

	assert.Equal(self.T(),
		deleteRequests(plain_at_limit.key, index_at_limit.key),
		fake_s3.requests())
}

func (self *LauncherTestSuite) newUploadsAroundKeyLimit(
	client_id, flow_id string) (plain_at_limit, index_at_limit, over_limit storedUpload) {

	key_length := func(length int, client_path string) storedUpload {
		base := len(self.newUploadWithAccessor(
			client_id, flow_id, "", client_path).key)
		return self.newUploadWithAccessor(client_id, flow_id,
			strings.Repeat("a", length-base), client_path)
	}
	plain_at_limit = key_length(1024, "plain")
	index_at_limit = key_length(1024, "index")
	over_limit = key_length(1025, "over")
	assert.Equal(self.T(), 1024, len(plain_at_limit.key))
	assert.Equal(self.T(), 1024, len(index_at_limit.key))
	assert.Equal(self.T(), 1025, len(over_limit.key))

	return plain_at_limit, index_at_limit, over_limit
}

func (self *LauncherTestSuite) TestDeleteFlowListsUploads() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.listuploads"
	flow_id := "F.listuploads"

	plain := self.newUpload(client_id, flow_id, "plain")
	sparse := self.newUpload(client_id, flow_id, "sparse")
	index_only := self.newUpload(client_id, flow_id, "indexonly")
	keys := []string{plain.key, sparse.key, sparse.index_key,
		index_only.key, index_only.index_key}
	for _, key := range keys {
		self.putObject(key)
	}

	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/plain", plain.components),
		uploadRow("/sparse", sparse.components),
		indexRow("/sparse", sparse.components),
		indexRow("/indexonly", index_only.components))

	expected := []string{
		plain.listed(),
		sparse.listed(), sparse.listed() + ".idx",
		index_only.listed(), index_only.listed() + ".idx",
	}
	sort.Strings(expected)

	responses, err := self.deleteFlow(config_obj, client_id, flow_id, false)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))
	for _, key := range keys {
		self.assertObjectKept(key)
	}

	responses, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))
	for _, key := range keys {
		self.assertObjectDeleted(key)
	}
}

func (self *LauncherTestSuite) TestDeleteFlowDeletesAndListsEachFileOnce() {
	config_obj := self.ConfigObj.VeloConf()
	flow_id := "F.deleteonce"

	for _, tc := range []struct {
		name         string
		client_id    string
		rows         func(upload storedUpload) []*ordereddict.Dict
		index_listed bool
	}{{
		name:      "data row",
		client_id: "C.oncedatarow",
		rows: func(upload storedUpload) []*ordereddict.Dict {
			return []*ordereddict.Dict{
				uploadRow("/sparse", upload.components),
			}
		},
	}, {
		name:      "data rows then index row",
		client_id: "C.oncedatarows",
		rows: func(upload storedUpload) []*ordereddict.Dict {
			return []*ordereddict.Dict{
				uploadRow("/sparse", upload.components),
				uploadRow("/sparse", upload.components),
				indexRow("/sparse", upload.components),
			}
		},
		index_listed: true,
	}, {
		name:      "index row then data rows",
		client_id: "C.onceindexrow",
		rows: func(upload storedUpload) []*ordereddict.Dict {
			return []*ordereddict.Dict{
				indexRow("/sparse", upload.components),
				uploadRow("/sparse", upload.components),
				uploadRow("/sparse", upload.components),
			}
		},
		index_listed: true,
	}, {
		name:      "index rows",
		client_id: "C.onceindexrows",
		rows: func(upload storedUpload) []*ordereddict.Dict {
			return []*ordereddict.Dict{
				indexRow("/sparse", upload.components),
				indexRow("/sparse", upload.components),
			}
		},
		index_listed: true,
	}, {
		name:      "interleaved rows",
		client_id: "C.onceinterleaved",
		rows: func(upload storedUpload) []*ordereddict.Dict {
			return []*ordereddict.Dict{
				uploadRow("/sparse", upload.components),
				indexRow("/sparse", upload.components),
				uploadRow("/sparse", upload.components),
				indexRow("/sparse", upload.components),
			}
		},
		index_listed: true,
	}} {
		self.Run(tc.name, func() {
			upload := self.newUpload(tc.client_id, flow_id, "sparse")
			fake_s3 := self.useFakeS3()

			self.seedFlowWithUploads(config_obj, tc.client_id, flow_id,
				tc.rows(upload)...)

			expected := []string{upload.listed()}
			if tc.index_listed {
				expected = append(expected, upload.listed()+".idx")
			}

			var responses []*services.DeleteFlowResponse
			var err error
			logs := self.logged("info", "Deleting file", func() {
				responses, err = self.deleteFlow(
					config_obj, tc.client_id, flow_id, false)
			})
			assert.NoError(self.T(), err)
			assert.Equal(self.T(), expected, self.listedUploads(responses))
			assert.Equal(self.T(), []string{}, fake_s3.requests())
			assert.Equal(self.T(), 0, len(logs))

			logs = self.logged("info", "Deleting file", func() {
				responses, err = self.deleteFlow(
					config_obj, tc.client_id, flow_id, true)
			})
			assert.NoError(self.T(), err)
			assert.Equal(self.T(), expected, self.listedUploads(responses))
			assert.Equal(self.T(),
				deleteRequests(upload.key, upload.index_key), fake_s3.requests())

			assert.Equal(self.T(), 1, len(logs))
			assert.Contains(self.T(), logs[0], upload.listed())
			assert.NotContains(self.T(), logs[0], ".idx")
		})
	}
}

// The filestore stores History.db as History.db_, so its index is shown
// as History.db.idx, like the upload of that name.
func (self *LauncherTestSuite) TestDeleteFlowDeletesFilesThatAreShownAlike() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deleteshownalike"
	flow_id := "F.deleteshownalike"

	database := self.newFilestoreUpload(
		uploadsPath(client_id, flow_id, "auto", "History.db"))
	named_like_index := self.newFilestoreUpload(
		uploadsPath(client_id, flow_id, "auto", "History.db.idx"))
	assert.Equal(self.T(),
		database.listed()+".idx", named_like_index.listed())
	assert.NotEqual(self.T(), database.index_key, named_like_index.key)

	fake_s3 := self.useFakeS3()

	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/History.db", database.components),
		indexRow("/History.db", database.components),
		uploadRow("/History.db.idx", named_like_index.components))

	expected := []string{database.listed(), database.listed() + ".idx",
		named_like_index.listed()}
	sort.Strings(expected)

	responses, err := self.deleteFlow(config_obj, client_id, flow_id, false)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))
	assert.Equal(self.T(), []string{}, fake_s3.requests())

	responses, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(), expected, self.listedUploads(responses))
	assert.Equal(self.T(),
		deleteRequests(database.key, database.index_key,
			named_like_index.key, named_like_index.index_key),
		fake_s3.requests())
}

func (self *LauncherTestSuite) TestDeleteFlowReturnsFailedUploadDelete() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deletefailed"
	flow_id := "F.deletefailed"

	upload := self.newUpload(client_id, flow_id, "upload")
	self.putObject(upload.key)
	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/upload", upload.components))

	// Every S3 call of a filestore with a cancelled context fails.
	ctx, cancel := context.WithCancel(self.Ctx)
	cancel()
	unavailable, err := filestore.NewS3Filestore(ctx, &config.Config{
		Config: config_proto.Config{OrgId: config_obj.OrgId},
		Cloud:  self.ConfigObj.Cloud,
	})
	assert.NoError(self.T(), err)

	restore := self.useFilestore(config_obj, unavailable)

	failures := self.logged("error", "Failed to delete file", func() {
		_, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	})
	assert.True(self.T(), errors.Is(err, context.Canceled),
		"error does not wrap the failed delete: %v", err)
	assert.Equal(self.T(), 1, len(failures))
	assert.Contains(self.T(), failures[0], upload.listed())

	assert.Equal(self.T(), 1,
		self.uploadMetadataRows(config_obj, client_id, flow_id))
	self.assertObjectKept(upload.key)

	restore()

	deletes := self.logged("info", "Deleting file", func() {
		_, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	})
	assert.NoError(self.T(), err)
	assert.Contains(self.T(), strings.Join(deletes, "\n"), upload.listed())

	assert.Equal(self.T(), 0,
		self.uploadMetadataRows(config_obj, client_id, flow_id))
	self.assertObjectDeleted(upload.key)
}

func (self *LauncherTestSuite) TestDeleteFlowReturnsFailedIndexDelete() {
	config_obj := self.ConfigObj.VeloConf()
	client_id := "C.deletefailedindex"
	flow_id := "F.deletefailedindex"

	upload := self.newUpload(client_id, flow_id, "upload")
	self.seedFlowWithUploads(config_obj, client_id, flow_id,
		uploadRow("/upload", upload.components))
	fake_s3 := self.useFakeS3(upload.index_key)

	var err error
	failures := self.logged("error", "Failed to delete file", func() {
		_, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	})

	var api_err smithy.APIError
	assert.True(self.T(),
		errors.As(err, &api_err) && api_err.ErrorCode() == "AccessDenied",
		"error is not the failed delete: %v", err)
	assert.Equal(self.T(),
		deleteRequests(upload.key, upload.index_key), fake_s3.requests())
	assert.Equal(self.T(), 1, len(failures))
	assert.Contains(self.T(), failures[0], upload.listed()+".idx")

	assert.Equal(self.T(), 1,
		self.uploadMetadataRows(config_obj, client_id, flow_id))

	fake_s3.denyOnly()

	_, err = self.deleteFlow(config_obj, client_id, flow_id, true)
	assert.NoError(self.T(), err)
	assert.Equal(self.T(),
		deleteRequests(upload.key, upload.index_key), fake_s3.requests())

	assert.Equal(self.T(), 0,
		self.uploadMetadataRows(config_obj, client_id, flow_id))
}

func (self *LauncherTestSuite) uploadMetadataRows(
	config_obj *config_proto.Config, client_id, flow_id string) int {

	reader, err := result_sets.NewResultSetReader(
		file_store.GetFileStore(config_obj),
		paths.NewFlowPathManager(client_id, flow_id).UploadMetadata())
	if err != nil {
		return 0
	}
	defer reader.Close()

	count := 0
	for range reader.Rows(self.Ctx) {
		count++
	}

	return count
}

func (self *LauncherTestSuite) logged(
	level, text string, f func()) []string {

	logging.ClearMemoryLogs()
	f()

	messages := []string{}
	for _, line := range logging.GetMemoryLogs() {
		entry := struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}{}
		err := json.Unmarshal([]byte(line), &entry)
		if err == nil && entry.Level == level &&
			strings.Contains(entry.Msg, text) {
			messages = append(messages, entry.Msg)
		}
	}

	return messages
}

func (self *LauncherTestSuite) listedUploads(
	responses []*services.DeleteFlowResponse) []string {

	return self.uploadResponses(responses, "")
}

func (self *LauncherTestSuite) skippedUploads(
	responses []*services.DeleteFlowResponse) []string {

	return self.uploadResponses(responses, notDeletedMessage)
}

// The vfs index entries are also of type Upload, without a VFSPath.
func (self *LauncherTestSuite) uploadResponses(
	responses []*services.DeleteFlowResponse, error_message string) []string {

	result := []string{}
	for _, response := range responses {
		if response.Type != "Upload" {
			continue
		}

		vfs_path, pres := response.Data.GetString("VFSPath")
		if !pres {
			continue
		}
		assert.True(self.T(),
			response.Error == "" ||
				response.Error == notDeletedMessage,
			"unexpected error for %v: %v", vfs_path, response.Error)

		if response.Error == error_message {
			result = append(result, vfs_path)
		}
	}
	sort.Strings(result)

	return result
}

type storedUpload struct {
	components []string
	key        string

	index_key string
}

func (self *LauncherTestSuite) newUpload(
	client_id, flow_id string, client_path ...string) storedUpload {

	return self.newUploadWithAccessor(client_id, flow_id, "auto", client_path...)
}

func (self *LauncherTestSuite) newUploadWithAccessor(
	client_id, flow_id, accessor string, client_path ...string) storedUpload {

	request := &uploads.UploadRequest{
		ClientId:   client_id,
		SessionId:  flow_id,
		Accessor:   accessor,
		Components: client_path,
	}

	index_request := *request
	index_request.Type = "idx"

	return storedUpload{
		components: filestore.S3ComponentsForClientUpload(request),
		key:        filestore.S3KeyForClientUpload(self.OrgId, request),
		index_key:  filestore.S3KeyForClientUpload(self.OrgId, &index_request),
	}
}

func (self *LauncherTestSuite) newFilestoreUpload(
	components []string) storedUpload {

	key := self.filestoreKey(components)

	return storedUpload{
		components: components,
		key:        key,
		index_key:  key + ".idx",
	}
}

func (self storedUpload) listed() string {
	return "fs:/" + strings.Join(self.components, "/")
}

func uploadsPath(client_id, flow_id string, rest ...string) []string {
	return append(slices.Clone(paths.NewFlowPathManager(client_id, flow_id).
		UploadContainer().Components()), rest...)
}

func uploadRow(vfs_path string, components []string) *ordereddict.Dict {
	return ordereddict.NewDict().
		Set("vfs_path", vfs_path).
		Set("_Components", components).
		Set("_Type", "")
}

func indexRow(vfs_path string, components []string) *ordereddict.Dict {
	return uploadRow(vfs_path+".idx", components).Set("_Type", "idx")
}

func (self *LauncherTestSuite) seedFlowWithUploads(
	config_obj *config_proto.Config, client_id, flow_id string,
	rows ...*ordereddict.Dict) {

	self.seedClient(config_obj, client_id)
	self.seedCollectionRecord(config_obj, completedFlow(client_id, flow_id))

	rs_writer, err := result_sets.NewResultSetWriter(
		file_store.GetFileStore(config_obj),
		paths.NewFlowPathManager(client_id, flow_id).UploadMetadata(),
		json.DefaultEncOpts(), utils.SyncCompleter, result_sets.TruncateMode)
	assert.NoError(self.T(), err)

	for _, row := range rows {
		rs_writer.Write(row)
	}
	rs_writer.Close()
}

func (self *LauncherTestSuite) deleteFlow(
	config_obj *config_proto.Config, client_id, flow_id string,
	really_do_it bool) ([]*services.DeleteFlowResponse, error) {

	launcher, err := services.GetLauncher(config_obj)
	assert.NoError(self.T(), err)

	return launcher.Storage().DeleteFlow(self.Ctx, config_obj,
		client_id, flow_id, "admin",
		services.DeleteFlowOptions{ReallyDoIt: really_do_it})
}

func (self *LauncherTestSuite) s3Client() *s3.Client {
	client, err := filestore.GetS3Client(self.ConfigObj)
	assert.NoError(self.T(), err)

	return client
}

type fakeS3 struct {
	bucket string

	mu       sync.Mutex
	denied   map[string]bool
	received []string
}

func (self *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/"+self.bucket+"/")

	self.mu.Lock()
	self.received = append(self.received, r.Method+" "+key)
	denied := self.denied[key]
	self.mu.Unlock()

	switch {
	case r.Method != http.MethodDelete:
		w.WriteHeader(http.StatusNotImplemented)

	case denied:
		// Not a 5xx, which the client retries, so a key is asked for once.
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<Error><Code>AccessDenied</Code>"+
			"<Message>Access Denied</Message></Error>")

	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// Denies exactly these keys from now on, or none if none are given.
func (self *fakeS3) denyOnly(keys ...string) {
	self.mu.Lock()
	defer self.mu.Unlock()

	self.denied = make(map[string]bool)
	for _, key := range keys {
		self.denied[key] = true
	}
}

func (self *fakeS3) requests() []string {
	self.mu.Lock()
	defer self.mu.Unlock()

	result := append([]string{}, self.received...)
	self.received = nil
	sort.Strings(result)

	return result
}

func deleteRequests(keys ...string) []string {
	result := []string{}
	for _, key := range keys {
		result = append(result, http.MethodDelete+" "+key)
	}
	sort.Strings(result)

	return result
}

func (self *LauncherTestSuite) useFakeS3(denied ...string) *fakeS3 {
	config_obj := self.ConfigObj.VeloConf()

	fake := &fakeS3{bucket: self.ConfigObj.Cloud.Bucket}
	fake.denyOnly(denied...)
	server := httptest.NewServer(fake)
	self.T().Cleanup(server.Close)

	cloud := self.ConfigObj.Cloud
	cloud.Endpoint = server.URL
	fake_filestore, err := filestore.NewS3Filestore(self.Ctx, &config.Config{
		Config: config_proto.Config{OrgId: config_obj.OrgId},
		Cloud:  cloud,
	})
	assert.NoError(self.T(), err)

	self.useFilestore(config_obj, fake_filestore)

	return fake
}

func (self *LauncherTestSuite) useFilestore(
	config_obj *config_proto.Config, impl api.FileStore) (restore func()) {

	original := file_store.GetFileStore(config_obj)
	file_store.OverrideFilestoreImplementation(config_obj, impl)

	restore = func() {
		file_store.OverrideFilestoreImplementation(config_obj, original)
	}
	self.T().Cleanup(restore)

	return restore
}

// The bucket is shared by the tests, so each removes what it stores.
func (self *LauncherTestSuite) putObject(key string) {
	t := self.T()
	client := self.s3Client()
	bucket := aws.String(self.ConfigObj.Cloud.Bucket)

	_, err := client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: bucket,
		Key:    aws.String(key),
		Body:   strings.NewReader("data"),
	})
	assert.NoError(t, err)

	t.Cleanup(func() {
		_, err := client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
			Bucket: bucket,
			Key:    aws.String(key),
		})
		assert.NoError(t, err)
	})
}

// The upload server joins the components without sanitizing them.
func (self *LauncherTestSuite) uploadServerKey(components []string) string {
	return "orgs/" + self.OrgId + "/" + strings.Join(components, "/")
}

func (self *LauncherTestSuite) filestoreKey(components []string) string {
	return filestore.PathspecToKey(self.ConfigObj,
		path_specs.NewUnsafeFilestorePath(components...).
			SetType(api.PATH_TYPE_FILESTORE_ANY))
}

func (self *LauncherTestSuite) assertObjectKept(key string) {
	assert.True(self.T(), self.objectExists(key),
		"object was deleted: %v", key)
}

func (self *LauncherTestSuite) assertObjectDeleted(key string) {
	assert.False(self.T(), self.objectExists(key),
		"object was not deleted: %v", key)
}

func (self *LauncherTestSuite) objectExists(key string) bool {
	_, err := self.s3Client().HeadObject(context.Background(), &s3.HeadObjectInput{
		Bucket: aws.String(self.ConfigObj.Cloud.Bucket),
		Key:    aws.String(key),
	})

	var api_err smithy.APIError
	if errors.As(err, &api_err) &&
		(api_err.ErrorCode() == "NotFound" || api_err.ErrorCode() == "NoSuchKey") {
		return false
	}
	assert.NoError(self.T(), err)

	return true
}
