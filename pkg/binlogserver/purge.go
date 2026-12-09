package binlogserver

import (
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

const (
	PurgeCommand       = "purge_binlogs"
	PurgeAppName       = "binlog-purger"
	PurgeContainerName = PurgeAppName
	purgeOutputFile    = "purge-output.json"
	terminationLogPath = "/dev/termination-log"
)

// purgeScript runs binlog_server, prints its output to the container logs and
// stores the JSON response in the termination message, so the operator can
// report the result without reading the pod logs.
const purgeScript = `output_path=$1
shift
"$@" >"$output_path"
rc=$?
cat "$output_path"
result=""
while IFS= read -r line || [ -n "$line" ]; do
	case "$line" in
	'{'*) result=$line ;;
	esac
done <"$output_path"
if [ -n "$result" ]; then
	printf '%s' "$result" >` + terminationLogPath + `
else
	cat "$output_path" >` + terminationLogPath + `
fi
exit $rc`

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

// PurgeJobUpTo returns the name of the last binary log the Job purges.
func PurgeJobUpTo(job *batchv1.Job) string {
	return job.GetAnnotations()[naming.AnnotationPurgeBinlogsUpTo.String()]
}

// PurgeJobLabels returns the labels set on purge Jobs and their pods.
func PurgeJobLabels(cr *apiv1.PerconaServerMySQL) map[string]string {
	return util.SSMapMerge(
		cr.GlobalLabels(),
		cr.Labels(PurgeAppName, naming.ComponentPITR),
	)
}

// PurgeJob returns a Job running "binlog_server purge_binlogs <config> <upTo>".
func PurgeJob(cr *apiv1.PerconaServerMySQL, spec *apiv1.BinlogServerSpec, initImage, upTo string) *batchv1.Job {
	labels := PurgeJobLabels(cr)
	jobAnnotations := util.SSMapMerge(cr.GlobalAnnotations(), map[string]string{
		naming.AnnotationPurgeBinlogsUpTo.String(): upTo,
	})

	volumes := []corev1.Volume{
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
		Command:         []string{"/bin/sh", "-c"},
		Args: []string{
			purgeScript,
			PurgeAppName,
			path.Join(BufferMountPath, purgeOutputFile),
			BinlogServerBinary,
			PurgeCommand,
			path.Join(ConfigMountPath, ConfigKey),
			upTo,
		},
		Env:     spec.Env,
		EnvFrom: spec.EnvFrom,
		VolumeMounts: []corev1.VolumeMount{
			{Name: ConfigVolumeName, MountPath: ConfigMountPath},
			{Name: bufferVolumeName, MountPath: BufferMountPath},
		},
		TerminationMessagePath:   terminationLogPath,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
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

	var initContainers []corev1.Container
	if s := spec.Storage.S3; s != nil && s.CABundle != nil && cr.CompareVersion("1.3.0") >= 0 {
		initContainer := k8s.InitContainer(
			cr,
			PurgeAppName,
			initImage,
			nil,
			spec.ImagePullPolicy,
			spec.ContainerSecurityContext,
			spec.Resources,
			[]corev1.VolumeMount{
				{Name: naming.S3CertsInputVolumeName, MountPath: naming.S3CertsInputMountPath, ReadOnly: true},
				{Name: naming.S3CertsVolumeName, MountPath: naming.S3CertsMountPath},
			},
		)
		initContainers = append(initContainers, initContainer)

		volumes = append(volumes, corev1.Volume{
			Name:     apiv1.BinVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		})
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

	podSpec := spec.Core(labels, volumes, initContainers, []corev1.Container{container})
	podSpec.RestartPolicy = corev1.RestartPolicyNever

	return &batchv1.Job{
		APIVersion:  "batch/v1",
		Kind:        "Job",
		Name:        PurgeJobName(cr),
		Namespace:   cr.Namespace,
		Labels:      labels,
		Annotations: jobAnnotations,
		Spec: batchv1.JobSpec{
			BackoffLimit: new(int32(1)),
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

// PurgeResponse is the response of "binlog_server purge_binlogs".
type PurgeResponse = SearchResponse

// ParsePurgeResponse parses the output of "binlog_server purge_binlogs".
// If the output contains multiple lines, the last JSON line is used.
func ParsePurgeResponse(output string) (*PurgeResponse, error) {
	output = strings.TrimSpace(output)
	if output == "" {
		return nil, errors.New("empty output")
	}

	lines := strings.Split(output, "\n")
	for _, line := range slices.Backward(lines) {
		line := strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		resp := new(PurgeResponse)
		if err := json.Unmarshal([]byte(line), resp); err != nil {
			return nil, errors.Wrap(err, "unmarshal purge response")
		}
		return resp, nil
	}

	return nil, errors.Errorf("no JSON response found in output: %s", output)
}

// BinlogNames returns the names of the binary logs in the response.
func (r *SearchResponse) BinlogNames() []string {
	if r == nil {
		return nil
	}
	names := make([]string, 0, len(r.Result))
	for _, e := range r.Result {
		names = append(names, e.Name)
	}
	return names
}
