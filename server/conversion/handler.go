package conversion

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	log "github.com/sirupsen/logrus"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1beta1"
	"github.com/argoproj/argo-cd/v3/util/env"
)

// defaultMaxRequestBodySize bounds the size of an incoming ConversionReview to
// prevent memory DoS. The limit is per-review, not per-object: kube-apiserver
// batches every item of a LIST that needs conversion into a single
// ConversionReview, with no chunking, so a large cluster's
// `kubectl get applications.v1beta1 -A` converts the whole result set in one
// request. Peak memory is a small multiple of the body size (decoded objects,
// converted objects, encoded response), so this default is sized to fit the
// deployment's memory limit; operators with very large Applications LISTs can
// raise it via ARGOCD_CONVERSION_WEBHOOK_MAX_REQUEST_BODY_SIZE together with
// the pod memory limit.
const defaultMaxRequestBodySize = 32 << 20

// Handler handles CRD conversion webhook requests for Application resources.
// It converts between v1alpha1 and v1beta1 API versions.
type Handler struct {
	maxRequestBodySize int64
}

// NewHandler creates a new conversion webhook handler.
func NewHandler() *Handler {
	return &Handler{
		maxRequestBodySize: env.ParseInt64FromEnv("ARGOCD_CONVERSION_WEBHOOK_MAX_REQUEST_BODY_SIZE", defaultMaxRequestBodySize, 1<<20, 1<<40),
	}
}

// ServeHTTP handles the conversion webhook request.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST is supported", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxRequestBodySize)
	defer r.Body.Close()

	// Decode straight off the limited reader instead of buffering the whole
	// body first — large LIST conversions would otherwise hold two copies of
	// the payload in memory at once.
	var review apiextensionsv1.ConversionReview
	if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
		if maxBytesErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
			log.WithError(err).Error("Conversion webhook request body exceeds the configured size limit")
			http.Error(w, fmt.Sprintf("request body exceeds the %d byte limit (configurable via ARGOCD_CONVERSION_WEBHOOK_MAX_REQUEST_BODY_SIZE)", maxBytesErr.Limit), http.StatusRequestEntityTooLarge)
			return
		}
		log.WithError(err).Error("Failed to unmarshal ConversionReview")
		http.Error(w, "failed to parse ConversionReview", http.StatusBadRequest)
		return
	}

	if review.Request == nil {
		log.Error("ConversionReview request is nil")
		http.Error(w, "ConversionReview request is nil", http.StatusBadRequest)
		return
	}

	response := h.convert(review.Request)
	review.Response = response
	// kube-apiserver only reads .response; dropping the request avoids
	// re-serializing every original object back into the response body.
	review.Request = nil

	// Encode into a buffer first so that an encode failure can return a clean
	// 500 instead of corrupting an already-started 200 response body.
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(review); err != nil {
		log.WithError(err).Error("Failed to encode ConversionReview response")
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(buf.Bytes()); err != nil {
		log.WithError(err).Error("Failed to write ConversionReview response")
	}
}

func (h *Handler) convert(req *apiextensionsv1.ConversionRequest) *apiextensionsv1.ConversionResponse {
	resp := &apiextensionsv1.ConversionResponse{
		UID: req.UID,
	}

	convertedObjects := make([]runtime.RawExtension, 0, len(req.Objects))

	for i, obj := range req.Objects {
		converted, err := h.convertObject(obj.Raw, req.DesiredAPIVersion)
		if err != nil {
			log.WithError(err).WithField("index", i).Error("Failed to convert object")
			resp.Result = metav1.Status{
				Status:  metav1.StatusFailure,
				Message: fmt.Sprintf("failed to convert object at index %d: %v", i, err),
			}
			return resp
		}
		convertedObjects = append(convertedObjects, runtime.RawExtension{Raw: converted})
	}

	resp.Result = metav1.Status{Status: metav1.StatusSuccess}
	resp.ConvertedObjects = convertedObjects
	return resp
}

func (h *Handler) convertObject(raw []byte, desiredVersion string) ([]byte, error) {
	// First, determine the current API version by partial unmarshal
	var meta struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("failed to extract apiVersion/kind: %w", err)
	}

	// Only handle Application conversions
	if meta.Kind != "Application" {
		return nil, fmt.Errorf("unsupported kind: %s (only Application is supported)", meta.Kind)
	}

	currentVersion := meta.APIVersion

	// Same version, no conversion needed
	if currentVersion == desiredVersion {
		return raw, nil
	}

	switch {
	case currentVersion == v1alpha1.SchemeGroupVersion.String() && desiredVersion == v1beta1.SchemeGroupVersion.String():
		return h.convertV1alpha1ToV1beta1(raw)

	case currentVersion == v1beta1.SchemeGroupVersion.String() && desiredVersion == v1alpha1.SchemeGroupVersion.String():
		return h.convertV1beta1ToV1alpha1(raw)

	default:
		return nil, fmt.Errorf("unsupported conversion: %s -> %s", currentVersion, desiredVersion)
	}
}

func (h *Handler) convertV1alpha1ToV1beta1(raw []byte) ([]byte, error) {
	var src v1alpha1.Application
	if err := json.Unmarshal(raw, &src); err != nil {
		return nil, fmt.Errorf("failed to unmarshal v1alpha1.Application: %w", err)
	}

	dst := v1beta1.ConvertFromV1alpha1(&src)

	result, err := json.Marshal(dst)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal v1beta1.Application: %w", err)
	}
	return preserveEmptySpecFields(raw, result, false)
}

func (h *Handler) convertV1beta1ToV1alpha1(raw []byte) ([]byte, error) {
	var src v1beta1.Application
	if err := json.Unmarshal(raw, &src); err != nil {
		return nil, fmt.Errorf("failed to unmarshal v1beta1.Application: %w", err)
	}

	dst := v1beta1.ConvertToV1alpha1(&src)

	result, err := json.Marshal(dst)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal v1alpha1.Application: %w", err)
	}
	emptySyncOptions := dst.Spec.SyncPolicy != nil && dst.Spec.SyncPolicy.SyncOptions != nil && len(dst.Spec.SyncPolicy.SyncOptions) == 0
	return preserveEmptySpecFields(raw, result, emptySyncOptions)
}
