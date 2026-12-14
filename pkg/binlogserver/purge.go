package binlogserver

import (
	"bytes"
	"context"
	"encoding/json"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/clientcmd"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

const (
	ListCommand        = "list"
	PurgeCommand       = "purge_binlogs"
	PurgeAppName       = "binlog-purger"
	PurgeContainerName = PurgeAppName

	// PurgerBinary is the helper that resolves the purge request and runs
	// "binlog_server purge_binlogs". It is copied from the operator image
	// by the init container.
	PurgerBinary = apiv1.BinVolumePath + "/binlog-purger"

	// PurgeTerminationGracePeriodSeconds is the minimum termination grace period
	// of purge pods. A purge that has started is not interrupted by the helper
	// when the pod is deleted, it is only killed once the grace period expires.
	PurgeTerminationGracePeriodSeconds int64 = 3600
)

// PurgeConfigSecretName returns the name of the secret holding the binlog server
// configuration used by the purge Job. The regular binlog server config secret
// is not used, since it is removed when binary log collection is disabled.
func PurgeConfigSecretName(cr *apiv1.PerconaServerMySQL) string {
	return cr.Name + "-" + PurgeAppName + "-config"
}

// PurgeJobName returns the name of the Job purging binary logs. There is at
// most one purge Job per cluster: the Job of the previous purge is kept (so its
// logs remain available) until the next purge is requested.
func PurgeJobName(cr *apiv1.PerconaServerMySQL) string {
	return naming.TruncateNameWithHash(cr.Name+"-"+PurgeAppName, validation.DNS1123LabelMaxLength, "-")
}

// PurgeJobRequest returns the purge request of the Job: either the name of the
// binary log to purge binary logs before or the timestamp to purge binary logs before.
func PurgeJobRequest(job *batchv1.Job) (to, before string) {
	a := job.GetAnnotations()
	return a[naming.AnnotationPurgeBinlogsTo.String()], a[naming.AnnotationPurgeBinlogsBefore.String()]
}

// PurgeJobLabels returns the labels set on purge Jobs and their pods.
func PurgeJobLabels(cr *apiv1.PerconaServerMySQL) map[string]string {
	return util.SSMapMerge(
		cr.GlobalLabels(),
		cr.Labels(PurgeAppName, naming.ComponentPITR),
	)
}

// PurgerArgs returns the arguments of the purge helper. Exactly one of to and before must be set.
func PurgerArgs(to, before string) []string {
	args := []string{"--config", path.Join(ConfigMountPath, ConfigKey)}
	if before != "" {
		return append(args, "--before", before)
	}
	return append(args, "--to", to)
}

// PurgeJob returns a Job purging binary logs with the purge helper.
// Exactly one of to (the binary log to purge binary logs before) and
// before (a timestamp) must be set.
func PurgeJob(cr *apiv1.PerconaServerMySQL, spec *apiv1.BinlogServerSpec, initImage, to, before string) *batchv1.Job {
	labels := PurgeJobLabels(cr)

	request := make(map[string]string)
	if before != "" {
		request[naming.AnnotationPurgeBinlogsBefore.String()] = before
	} else {
		request[naming.AnnotationPurgeBinlogsTo.String()] = to
	}
	jobAnnotations := util.SSMapMerge(cr.GlobalAnnotations(), request)

	volumes := []corev1.Volume{
		{
			Name:     apiv1.BinVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		{
			Name:     bufferVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
		ConfigVolume(cr, PurgeConfigSecretName(cr)),
	}

	container := corev1.Container{
		Name:            PurgeContainerName,
		Image:           spec.Image,
		ImagePullPolicy: spec.ImagePullPolicy,
		Command:         []string{PurgerBinary},
		Args:            PurgerArgs(to, before),
		Env:             spec.Env,
		EnvFrom:         spec.EnvFrom,
		VolumeMounts: []corev1.VolumeMount{
			{Name: apiv1.BinVolumeName, MountPath: apiv1.BinVolumePath},
			{Name: ConfigVolumeName, MountPath: ConfigMountPath},
			{Name: bufferVolumeName, MountPath: BufferMountPath},
		},
		// The helper writes the PurgeResult to the termination message. If it
		// crashes before that, the tail of its output is used instead.
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext:          spec.ContainerSecurityContext,
		Resources:                spec.Resources,
	}

	if spec.KeyringSecret != nil {
		volumes = append(volumes, corev1.Volume{
			Name: keyringVolumeName,
			Secret: &corev1.SecretVolumeSource{
				SecretName: spec.KeyringSecret.Name,
			},
		})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      keyringVolumeName,
			MountPath: keyringMountPath,
		})
	}

	// Binlog purge requires crVersion >= 1.4.0, which always supports S3 CA bundles
	// and ships the purge helper in the init image.
	var initMounts []corev1.VolumeMount
	if s := spec.Storage.S3; s != nil && s.CABundle != nil {
		initMounts = []corev1.VolumeMount{
			{Name: naming.S3CertsInputVolumeName, MountPath: naming.S3CertsInputMountPath, ReadOnly: true},
			{Name: naming.S3CertsVolumeName, MountPath: naming.S3CertsMountPath},
		}

		volumes = append(volumes, k8s.S3CertVolumes([]apiv1.CABundleSecretSelector{*s.CABundle})...)
		volumes = append(volumes, corev1.Volume{
			Name:     naming.S3CertsVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		})

		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      naming.S3CertsVolumeName,
			MountPath: naming.SystemCABundlePath,
			SubPath:   "ca-bundle.crt",
			ReadOnly:  true,
		})
	}
	initContainer := k8s.InitContainer(
		cr,
		PurgeAppName,
		initImage,
		nil,
		spec.ImagePullPolicy,
		spec.ContainerSecurityContext,
		spec.Resources,
		initMounts,
	)

	podSpec := spec.Core(labels, volumes, []corev1.Container{initContainer}, []corev1.Container{container})
	podSpec.RestartPolicy = corev1.RestartPolicyNever
	// The purge helper doesn't interrupt a purge that has started when the pod
	// is deleted: give the purge enough time to finish before it is killed.
	if gp := podSpec.TerminationGracePeriodSeconds; gp == nil || *gp < PurgeTerminationGracePeriodSeconds {
		podSpec.TerminationGracePeriodSeconds = new(PurgeTerminationGracePeriodSeconds)
	}

	return &batchv1.Job{
		APIVersion:  "batch/v1",
		Kind:        "Job",
		Name:        PurgeJobName(cr),
		Namespace:   cr.Namespace,
		Labels:      labels,
		Annotations: jobAnnotations,
		Spec: batchv1.JobSpec{
			BackoffLimit:         new(int32(1)),
			PodReplacementPolicy: new(batchv1.Failed),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: cr.GlobalAnnotations(),
				},
				Spec: podSpec,
			},
		},
	}
}

// Statuses of the responses of "binlog_server list" and "binlog_server purge_binlogs".
const (
	ResponseStatusSuccess = "success"
	ResponseStatusWarning = "warning"
	ResponseStatusError   = "error"
)

// PurgeResponse is the response of "binlog_server purge_binlogs". The "warning"
// status means that some of the binary logs could not be deleted.
type PurgeResponse = SearchResponse

// ListResponse is the response of "binlog_server list".
type ListResponse = SearchResponse

// ParsePurgeResponse parses the output of "binlog_server purge_binlogs".
func ParsePurgeResponse(output string) (*PurgeResponse, error) {
	resp := new(PurgeResponse)
	if err := parseLastJSON(output, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ParseListResponse parses the output of "binlog_server list".
func ParseListResponse(output string) (*ListResponse, error) {
	resp := new(ListResponse)
	if err := parseLastJSON(output, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PurgeStatus is the status of a purge reported by the purge helper.
type PurgeStatus string

const (
	// PurgeStatusSuccess means that all requested binary logs were purged.
	PurgeStatusSuccess PurgeStatus = "success"
	// PurgeStatusWarning means that only some of the requested binary logs were purged.
	PurgeStatusWarning PurgeStatus = "warning"
	// PurgeStatusError means that no binary logs were purged.
	PurgeStatusError PurgeStatus = "error"
	// PurgeStatusNothingToPurge means that no binary log matches the request.
	PurgeStatusNothingToPurge PurgeStatus = "nothing_to_purge"
	// PurgeStatusInvalidRequest means that the requested binary log is not in
	// the storage. No binary logs were purged.
	PurgeStatusInvalidRequest PurgeStatus = "invalid_request"
)

// PurgeResult is the result reported by the purge helper. It is written to
// the termination message of the purge container, so it must stay small.
type PurgeResult struct {
	Status PurgeStatus `json:"status"`
	// UpTo is the last binary log requested to purge.
	UpTo string `json:"up_to,omitempty"`
	// First is the first binary log binlog_server tried to purge.
	First string `json:"first,omitempty"`
	// Purged is the number of binary logs binlog_server tried to purge.
	Purged  int    `json:"purged,omitempty"`
	Message string `json:"message,omitempty"`
}

// ParsePurgeResult parses the result reported by the purge helper.
func ParsePurgeResult(output string) (*PurgeResult, error) {
	result := new(PurgeResult)
	if err := parseLastJSON(output, result); err != nil {
		return nil, err
	}
	switch result.Status {
	case PurgeStatusSuccess, PurgeStatusWarning, PurgeStatusError, PurgeStatusNothingToPurge, PurgeStatusInvalidRequest:
		return result, nil
	default:
		return nil, errors.Errorf("unknown purge status %q", result.Status)
	}
}

// parseLastJSON decodes the last top-level JSON object of the output into v.
// binlog_server logs to stdout, so its responses follow the log lines. The
// response may be printed on a single line or indented on multiple lines.
func parseLastJSON(output string, v any) error {
	output = strings.TrimSpace(output)
	if output == "" {
		return errors.New("empty output")
	}

	lines := strings.SplitAfter(output, "\n")
	offset := len(output)
	for _, line := range slices.Backward(lines) {
		offset -= len(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}

		decoder := json.NewDecoder(strings.NewReader(output[offset:]))
		if err := decoder.Decode(v); err != nil {
			continue
		}
		if strings.TrimSpace(output[offset+int(decoder.InputOffset()):]) != "" {
			continue
		}
		return nil
	}

	return errors.Errorf("no JSON response found in output: %s", output)
}

// ErrNothingToPurge is returned by LastBinlogBefore and BinlogBeforeName if no binary log can be purged.
var ErrNothingToPurge = errors.New("no binary logs to purge")

// ErrBinlogNotFound is returned by BinlogBeforeName if the binary log is not in the storage.
var ErrBinlogNotFound = errors.New("binary log is not present in the storage")

// BinlogBeforeName returns the name of the binary log preceding the given one,
// so that purging up to it removes all binary logs before the given one, like
// MySQL's PURGE BINARY LOGS TO. The binary logs must be in the order returned
// by "binlog_server list". ErrNothingToPurge is returned if the given binary
// log is the oldest one and ErrBinlogNotFound if it is not in the list.
func BinlogBeforeName(binlogs []BinlogEntry, name string) (string, error) {
	for i, binlog := range binlogs {
		if binlog.Name != name {
			continue
		}
		if i == 0 {
			return "", ErrNothingToPurge
		}
		return binlogs[i-1].Name, nil
	}
	return "", errors.Wrapf(ErrBinlogNotFound, "binary log %s", name)
}

// ParsePurgeTimestamp parses a timestamp in RFC3339 or "2006-01-02 15:04:05" (UTC)
// format. The result is truncated to seconds, the precision of binlog_server timestamps.
func ParsePurgeTimestamp(value string) (time.Time, error) {
	formatted, err := parsePITRDate(value)
	if err != nil {
		return time.Time{}, errors.Errorf("invalid timestamp %q, expected RFC3339 or %q", value, "2006-01-02 15:04:05")
	}
	return time.Parse(binlogTimestampLayout, formatted)
}

// LastBinlogBefore returns the name of the newest binary log such that it and
// all binary logs before it contain only events older than before. The binary
// logs must be in the order returned by "binlog_server list". The latest binary
// log is never returned, since binlog_server doesn't allow purging it.
// ErrNothingToPurge is returned if there is no such binary log.
func LastBinlogBefore(binlogs []BinlogEntry, before time.Time) (string, error) {
	last := ""
	for _, binlog := range binlogs[:max(len(binlogs)-1, 0)] {
		// A binary log without events has no timestamps. It can only be the
		// latest one, but stop here to be safe.
		if binlog.MaxTimestamp == "" {
			break
		}
		maxTimestamp, err := time.Parse(binlogTimestampLayout, binlog.MaxTimestamp)
		if err != nil {
			return "", errors.Wrapf(err, "parse max_timestamp %s of binlog %s", binlog.MaxTimestamp, binlog.Name)
		}
		if !maxTimestamp.Before(before) {
			break
		}
		last = binlog.Name
	}

	if last == "" {
		return "", ErrNothingToPurge
	}
	return last, nil
}

// ResolvePurgeTarget returns the name of the last binary log to purge for a
// request by binary log name (to) or by timestamp (before). Exactly one of them
// must be set. See BinlogBeforeName and LastBinlogBefore.
func ResolvePurgeTarget(binlogs []BinlogEntry, to, before string) (string, error) {
	if before == "" {
		return BinlogBeforeName(binlogs, to)
	}
	timestamp, err := ParsePurgeTimestamp(before)
	if err != nil {
		return "", err
	}
	return LastBinlogBefore(binlogs, timestamp)
}

// ListBinlogs runs "binlog_server list" in the running binlog server pod.
// The list mode is read-only, so it is safe to run while binlog server pulls binary logs.
func ListBinlogs(ctx context.Context, cl client.Client, cliCmd clientcmd.Client, cr *apiv1.PerconaServerMySQL) (*ListResponse, error) {
	pod, err := GetBinlogServerPod(ctx, cl, cr, nil)
	if err != nil {
		return nil, errors.Wrap(err, "get binlog server pod")
	}

	cmd := []string{BinlogServerBinary, ListCommand, path.Join(ConfigMountPath, ConfigKey)}
	var stdout, stderr bytes.Buffer
	if err := cliCmd.Exec(ctx, pod, AppName, cmd, nil, &stdout, &stderr, false); err != nil {
		return nil, errors.Wrapf(err, "exec binlog_server %s: stdout: %s stderr: %s", ListCommand, stdout.String(), stderr.String())
	}

	resp, err := ParseListResponse(stdout.String())
	if err != nil {
		return nil, errors.Wrap(err, "parse response")
	}
	if resp.Status != ResponseStatusSuccess {
		return nil, errors.Errorf("binlog_server %s failed: %s", ListCommand, resp.Message)
	}
	return resp, nil
}
