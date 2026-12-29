package handlers

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"

	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
)

// GetAttributes implements GET /{bucket}/{key}?attributes. The requested
// attribute names come from the x-amz-object-attributes header, not from the
// query string; the query parameter is only the API selector.
func (h *ObjectHandler) GetAttributes(w http.ResponseWriter, r *http.Request, bucket, key string) {
	// SDKs may send one header line per requested attribute, so join all
	// values instead of reading only the first one.
	rawAttributes := strings.Join(r.Header.Values("x-amz-object-attributes"), ",")
	if strings.TrimSpace(rawAttributes) == "" {
		WriteS3ErrorWithMessage(w, "InvalidRequest", http.StatusBadRequest, r.URL.Path,
			"Missing required header x-amz-object-attributes")
		return
	}
	want := map[string]bool{}
	for _, part := range strings.Split(rawAttributes, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		switch name {
		case "etag", "objectsize", "storageclass", "checksum":
			want[name] = true
		case "objectparts", "restorestatus":
			WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
				fmt.Sprintf("GetObjectAttributes attribute %q is not implemented", part))
			return
		default:
			WriteS3ErrorWithMessage(w, "InvalidRequest", http.StatusBadRequest, r.URL.Path,
				fmt.Sprintf("Unknown object attribute %q", part))
			return
		}
	}
	if len(want) == 0 {
		WriteS3ErrorWithMessage(w, "InvalidRequest", http.StatusBadRequest, r.URL.Path,
			"x-amz-object-attributes did not contain any attributes")
		return
	}

	info, err := h.backend.HeadObject(bucket, key)
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}

	result := getObjectAttributesResult{XMLNS: "http://s3.amazonaws.com/doc/2006-03-01/"}
	if want["etag"] {
		result.ETag = quoteETag(info.ETag)
	}
	if want["objectsize"] {
		size := info.Size
		result.ObjectSize = &size
	}
	if want["storageclass"] {
		result.StorageClass = "STANDARD"
	}
	if want["checksum"] && info.ChecksumAlgorithm != "" && info.ChecksumValue != "" {
		algorithm, ok := checksum.ParseAlgorithm(info.ChecksumAlgorithm)
		if ok {
			attrChecksum := &objectAttributesChecksum{ChecksumType: info.ChecksumType}
			switch algorithm {
			case checksum.CRC32:
				attrChecksum.CRC32 = info.ChecksumValue
			case checksum.CRC32C:
				attrChecksum.CRC32C = info.ChecksumValue
			case checksum.CRC64NVME:
				attrChecksum.CRC64NVME = info.ChecksumValue
			case checksum.SHA1:
				attrChecksum.SHA1 = info.ChecksumValue
			case checksum.SHA256:
				attrChecksum.SHA256 = info.ChecksumValue
			}
			result.Checksum = attrChecksum
		}
	}

	SetStandardHeaders(w)
	w.Header().Set("Last-Modified", info.LastModified.UTC().Format(http.TimeFormat))
	WriteXML(w, http.StatusOK, result)
}

type getObjectAttributesResult struct {
	XMLName      xml.Name                  `xml:"GetObjectAttributesResult"`
	XMLNS        string                    `xml:"xmlns,attr"`
	ETag         string                    `xml:"ETag,omitempty"`
	ObjectSize   *int64                    `xml:"ObjectSize,omitempty"`
	StorageClass string                    `xml:"StorageClass,omitempty"`
	Checksum     *objectAttributesChecksum `xml:"Checksum,omitempty"`
}

type objectAttributesChecksum struct {
	CRC32        string `xml:"ChecksumCRC32,omitempty"`
	CRC32C       string `xml:"ChecksumCRC32C,omitempty"`
	CRC64NVME    string `xml:"ChecksumCRC64NVME,omitempty"`
	SHA1         string `xml:"ChecksumSHA1,omitempty"`
	SHA256       string `xml:"ChecksumSHA256,omitempty"`
	ChecksumType string `xml:"ChecksumType,omitempty"`
}
