package mysql

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/flosch/pongo2"
	"github.com/go-ini/ini"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/config"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql/autoconfig"
	"github.com/percona/percona-server-mysql-operator/pkg/naming"
	"github.com/percona/percona-server-mysql-operator/pkg/util"
)

type Configurable apiv1.PerconaServerMySQL

func (c *Configurable) GetConfigMapName() string {
	cr := apiv1.PerconaServerMySQL(*c)
	return ConfigMapName(&cr)
}

func (c *Configurable) GetConfigMapKey() string {
	return CustomConfigKey
}

func (c *Configurable) GetConfiguration() string {
	cr := apiv1.PerconaServerMySQL(*c)
	cfg := cr.Spec.MySQL.Configuration
	if strings.TrimSpace(cfg) == "" {
		return cfg
	}
	return withMySQLdSection(cfg)
}

func (c *Configurable) GetResources() corev1.ResourceRequirements {
	cr := apiv1.PerconaServerMySQL(*c)
	return cr.Spec.MySQL.Resources
}

func (c *Configurable) ExecuteConfigurationTemplate(input string, memory *resource.Quantity) (string, error) {
	set, err := util.SandboxedTemplateSet()
	if err != nil {
		return "", errors.Wrap(err, "create sandboxed template set")
	}
	tmpl, err := set.FromString(input)
	if err != nil {
		return "", errors.Wrap(err, "parse template")
	}
	result, err := tmpl.Execute(pongo2.Context{"containerMemoryLimit": memory.Value()})
	if err != nil {
		return "", errors.Wrap(err, "execute template")
	}
	return result, nil
}

// loose_x and x are the same variable to mysqld and to SET GLOBAL.
var loosePrefix = regexp.MustCompile(`^loose[-_]`)

// IsLooseVariable reports whether key carries the loose prefix.
func IsLooseVariable(key string) bool {
	return loosePrefix.MatchString(key)
}

// CanonicalVariableName strips the loose prefix and spells the name with
// underscores: my.cnf takes max-connections too, SET GLOBAL does not.
func CanonicalVariableName(key string) string {
	return config.UnderscoreName(loosePrefix.ReplaceAllString(key, ""))
}

// GetAutoTuneParams derives innodb_buffer_pool_size, innodb_buffer_pool_chunk_size
// and max_connections from the given memory quantity.
func GetAutoTuneParams(cr *apiv1.PerconaServerMySQL, q *resource.Quantity) (string, error) {
	autotuneParams := ""

	poolSize := q.Value() * int64(50) / int64(100)
	instances := int64(1)                 // default value
	chunkSize := int64(1024 * 1024 * 128) // default value

	// Adjust innodb_buffer_pool_chunk_size
	// If innodb_buffer_pool_size is bigger than 1Gi, innodb_buffer_pool_instances is set to 8.
	// By default, innodb_buffer_pool_chunk_size is 128Mi and innodb_buffer_pool_size needs to be
	// multiple of innodb_buffer_pool_chunk_size * innodb_buffer_pool_instances.
	// More info: https://dev.mysql.com/doc/refman/8.0/en/innodb-buffer-pool-resize.html
	if poolSize > int64(1073741824) {
		instances = 8
		chunkSize = poolSize / instances
		// innodb_buffer_pool_chunk_size can be increased or decreased in units of 1Mi (1048576 bytes).
		// That's why we should strip redundant bytes
		chunkSize -= chunkSize % (1048576)
		poolSize = instances * chunkSize
	} else if poolSize%(instances*chunkSize) != 0 {
		// Buffer pool size must always
		// be equal to or a multiple of innodb_buffer_pool_chunk_size * innodb_buffer_pool_instances.
		// If not, this value will be adjusted
		poolSize += (instances * chunkSize) - poolSize%(instances*chunkSize)
	}

	conf := config.UnderscoreName(cr.Spec.MySQL.Configuration)
	if !strings.Contains(conf, "innodb_buffer_pool_size") {
		poolSizeVal := strconv.FormatInt(poolSize, 10)
		autotuneParams += "\ninnodb_buffer_pool_size=" + poolSizeVal

		if !strings.Contains(conf, "innodb_buffer_pool_chunk_size") {
			chunkSizeVal := strconv.FormatInt(chunkSize, 10)
			autotuneParams += "\ninnodb_buffer_pool_chunk_size=" + chunkSizeVal
		}
	}

	if !strings.Contains(conf, "max_connections") {
		divider := int64(12582880)
		if q.Value() < divider {
			return "", errors.New("not enough memory set in requests. Must be >= 12Mi")
		}
		maxConnSize := q.Value() / divider
		maxConnSizeVal := strconv.FormatInt(maxConnSize, 10)
		autotuneParams += "\nmax_connections=" + maxConnSizeVal
	}

	return autotuneParams, nil
}

// EffectiveResource returns the limit, else the request, else nil.
func EffectiveResource(res corev1.ResourceRequirements, name corev1.ResourceName) *resource.Quantity {
	if q, ok := res.Limits[name]; ok {
		return &q
	}
	if q, ok := res.Requests[name]; ok {
		return &q
	}
	return nil
}

// GetAutoConfigParams derives a full set of mysqld parameters from the pod's
// CPU/memory allocation, the workload profile, the version and the topology.
func GetAutoConfigParams(cr *apiv1.PerconaServerMySQL, version string, cpu, memory *resource.Quantity, storage int64) (string, error) {
	if cpu == nil || cpu.IsZero() {
		return "", errors.New("cpu is required for autoconfig")
	}
	if memory == nil || memory.IsZero() {
		return "", errors.New("memory is required for autoconfig")
	}

	ver, err := parseMySQLVersion(version)
	if err != nil {
		return "", errors.Wrap(err, "parse mysql version")
	}

	dbType := autoconfig.DBTypeGroupReplication
	if cr.Spec.MySQL.IsAsync() {
		dbType = autoconfig.DBTypeAsync
	}

	res, err := autoconfig.Calculate(autoconfig.Request{
		DBType:      dbType,
		CPU:         int(cpu.MilliValue()),
		MemoryBytes: memory.Value(),
		Version:     ver,
		LoadType:    autoConfigLoadType(cr.Spec.MySQL.AutoConfig.LoadType),
	})
	if err != nil {
		return "", errors.Wrap(err, "calculate configuration")
	}

	params, err := res.MySQLdParams()
	if err != nil {
		return "", errors.Wrap(err, "get mysqld params")
	}

	if err := checkRedoLogFits(storage, params); err != nil {
		return "", err
	}

	// a stable payload keeps the config hash from churning
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	for _, name := range names {
		b.WriteString("\n")
		b.WriteString(name)
		b.WriteString("=")
		b.WriteString(params[name])
	}
	return b.String(), nil
}

// ErrInsufficientStorage reports that the data volume cannot host the redo log
// the calculated configuration asks for.
var ErrInsufficientStorage = errors.New("data volume is too small for the calculated configuration")

const maxRedoLogPercent = 25

// DataVolumeSize returns the size the cr asks for the MySQL data volume, or zero
// when nothing in the spec bounds it.
func DataVolumeSize(cr *apiv1.PerconaServerMySQL) int64 {
	vs := cr.Spec.MySQL.VolumeSpec
	if vs == nil {
		return 0
	}

	if pvc := vs.PersistentVolumeClaim; pvc != nil {
		if q, ok := pvc.Resources.Requests[corev1.ResourceStorage]; ok {
			return q.Value()
		}
		if q, ok := pvc.Resources.Limits[corev1.ResourceStorage]; ok {
			return q.Value()
		}
		return 0
	}

	if vs.HostPath != nil {
		return 0
	}

	if vs.EmptyDir != nil && vs.EmptyDir.SizeLimit != nil {
		return vs.EmptyDir.SizeLimit.Value()
	}

	return 0
}

// checkRedoLogFits rejects a calculated configuration whose redo log claims more
// than maxRedoLogPercent of the data volume. mysqld preallocates it in full, so
// an oversized redo log stops the node from starting or cloning.
func checkRedoLogFits(storage int64, params map[string]string) error {
	if storage == 0 {
		return nil
	}

	redo, err := redoLogBytes(params)
	if err != nil || redo == 0 {
		return err
	}

	if redo <= storage*maxRedoLogPercent/100 {
		return nil
	}

	return errors.Wrapf(ErrInsufficientStorage,
		"the calculated configuration needs a %d byte redo log, more than %d%% of the %d byte data volume; "+
			"give mysql.volumeSpec.persistentVolumeClaim at least %d bytes, or lower the memory in mysql.resources",
		redo, maxRedoLogPercent, storage, redo*100/maxRedoLogPercent)
}

// redoLogBytes totals the disk the calculated redo log will occupy.
func redoLogBytes(params map[string]string) (int64, error) {
	get := func(name string) (int64, error) {
		v, ok := params[name]
		if !ok {
			return 0, nil
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, errors.Wrapf(err, "parse %s value %q", name, v)
		}
		return n, nil
	}

	capacity, err := get("innodb_redo_log_capacity")
	if err != nil {
		return 0, err
	}
	if capacity > 0 {
		return capacity, nil
	}

	// Pre-8.4 spelling: total is the file size times the number of files.
	size, err := get("innodb_log_file_size")
	if err != nil {
		return 0, err
	}
	files, err := get("innodb_log_files_in_group")
	if err != nil {
		return 0, err
	}
	if files == 0 {
		files = 1
	}
	return size * files, nil
}

func autoConfigLoadType(lt apiv1.AutoConfigLoadType) int {
	switch lt {
	case apiv1.AutoConfigLoadTypeMostlyReads:
		return autoconfig.LoadTypeMostlyReads
	case apiv1.AutoConfigLoadTypeEqualReadsWrites:
		return autoconfig.LoadTypeEqualReadsWrites
	case apiv1.AutoConfigLoadTypeHeavyWrites:
		return autoconfig.LoadTypeHeavyWrites
	default:
		return autoconfig.LoadTypeSomeWrites
	}
}

func parseMySQLVersion(s string) (autoconfig.Version, error) {
	if strings.TrimSpace(s) == "" {
		return autoconfig.Version{}, errors.New("version is empty")
	}
	parsed, err := v.NewVersion(s)
	if err != nil {
		return autoconfig.Version{}, err
	}
	seg := parsed.Segments()
	ver := autoconfig.Version{}
	if len(seg) > 0 {
		ver.Major = seg[0]
	}
	if len(seg) > 1 {
		ver.Minor = seg[1]
	}
	if len(seg) > 2 {
		ver.Patch = seg[2]
	}
	return ver, nil
}

// HasUserConfig reports whether the user supplied a MySQL configuration of their
// own, through mysql.configuration or by creating the ConfigMap or Secret directly.
func HasUserConfig(
	ctx context.Context,
	cl client.Reader,
	cr *apiv1.PerconaServerMySQL,
) (bool, error) {
	if strings.TrimSpace(cr.Spec.MySQL.Configuration) != "" {
		return true, nil
	}

	configurable := Configurable(*cr)
	nn := types.NamespacedName{Name: configurable.GetConfigMapName(), Namespace: cr.Namespace}

	cm := &corev1.ConfigMap{}
	if err := cl.Get(ctx, nn, cm); client.IgnoreNotFound(err) != nil {
		return false, errors.Wrap(err, "get configmap")
	} else if err == nil && !metav1.IsControlledBy(cm, cr) &&
		strings.TrimSpace(readConfig(cm, configurable)) != "" {
		return true, nil
	}

	secret := &corev1.Secret{}
	if err := cl.Get(ctx, nn, secret); client.IgnoreNotFound(err) != nil {
		return false, errors.Wrap(err, "get secret")
	} else if err == nil && strings.TrimSpace(readConfig(secret, configurable)) != "" {
		return true, nil
	}

	return false, nil
}

// GetConfig merges the configuration mysqld runs with, in order: autoConf, the
// user configuration and the user secret.
func GetConfig(
	ctx context.Context,
	cl client.Reader,
	cr *apiv1.PerconaServerMySQL,
	autoConf string,
) (config.Section, error) {
	configurable := Configurable(*cr)
	cmName := configurable.GetConfigMapName()
	nn := types.NamespacedName{Name: cmName, Namespace: cr.Namespace}
	parts := make([]string, 0, 3)

	if autoConf != "" {
		parts = append(parts, autoConf)
	}

	// rendered from the cr: the cache can still hold the ConfigMap revision
	// from before this reconcile wrote it
	if rendered, err := k8s.RenderConfiguration(&configurable); err != nil {
		return config.EmptySection, errors.Wrap(err, "render user configuration")
	} else if strings.TrimSpace(rendered) != "" {
		parts = append(parts, rendered)
	} else {
		// a ConfigMap this cr owns was rendered from the cleared configuration
		cm := &corev1.ConfigMap{}
		if err := cl.Get(ctx, nn, cm); client.IgnoreNotFound(err) != nil {
			return config.EmptySection, errors.Wrap(err, "get configmap")
		} else if err == nil && !metav1.IsControlledBy(cm, cr) {
			parts = append(parts, readConfig(cm, configurable))
		}
	}

	secret := &corev1.Secret{}
	if err := cl.Get(ctx, nn, secret); client.IgnoreNotFound(err) != nil {
		return config.EmptySection, errors.Wrap(err, "get secret")
	} else if err == nil {
		parts = append(parts, readConfig(secret, configurable))
	}

	if len(parts) == 0 {
		return config.EmptySection, nil
	}

	merged, err := config.NewSection(config.NewSectionOpts{SectionName: "mysqld"})
	if err != nil {
		return config.EmptySection, errors.Wrap(err, "create config section")
	}

	for _, part := range parts {
		section, err := config.ParseSection(io.NopCloser(strings.NewReader(withMySQLdSection(part))), "mysqld")
		if err != nil {
			return config.EmptySection, errors.Wrap(err, "parse config section")
		}

		for _, k := range section.Keys() {
			if err := overrideKey(&merged.Section, k); err != nil {
				return config.EmptySection, errors.Wrapf(err, "merge key %s", k.Name())
			}
		}
	}

	return *merged, nil
}

// overrideKey sets key in section in place of every key with the same canonical
// variable name. Parts are merged user configuration last, so the surviving key
// is the user's.
func overrideKey(section *ini.Section, key *ini.Key) error {
	for _, k := range section.Keys() {
		if CanonicalVariableName(k.Name()) == CanonicalVariableName(key.Name()) {
			section.DeleteKey(k.Name())
		}
	}
	_, err := section.NewKey(key.Name(), key.Value())
	return err
}

func withMySQLdSection(part string) string {
	for line := range strings.SplitSeq(part, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			return part
		}
		break
	}
	return "[mysqld]\n" + part
}

func readConfig(object client.Object, cfg Configurable) string {
	switch obj := object.(type) {
	case *corev1.ConfigMap:
		return obj.Data[cfg.GetConfigMapKey()]
	case *corev1.Secret:
		return string(obj.Data[cfg.GetConfigMapKey()])
	default:
		return ""
	}
}

func GetLastAppliedConfig(
	sts *appsv1.StatefulSet,
) (config.Section, error) {
	val, ok := sts.GetAnnotations()[naming.AnnotationLastAppliedConfig.String()]
	if !ok {
		return config.EmptySection, nil
	}

	result, err := config.NewSection(config.NewSectionOpts{})
	if err != nil {
		return config.EmptySection, errors.Wrap(err, "create section")
	}

	if err := result.FromJSON(io.NopCloser(strings.NewReader(val)), "mysqld"); err != nil {
		return config.EmptySection, errors.Wrap(err, "parse section from JSON")
	}
	return *result, nil
}

func FormatConfigValue(value string) string {
	value = strings.TrimSpace(value)

	if _, err := strconv.ParseFloat(value, 64); err == nil {
		return value
	}

	if expanded, ok := expandByteSuffix(value); ok {
		return expanded
	}

	switch strings.ToLower(value) {
	case "true", "on":
		return "ON"
	case "false", "off":
		return "OFF"
	}

	return QuoteLiteral(value)
}

// MatchesConfigValue reports whether the raw value mysqld currently holds is
// the one the already formatted value asks for.
func MatchesConfigValue(current, formatted string) bool {
	if FormatConfigValue(current) == formatted {
		return true
	}

	c, cok := canonicalBool(current)
	f, fok := canonicalBool(formatted)
	return cok && fok && c == f
}

func canonicalBool(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "true", "1":
		return "ON", true
	case "off", "false", "0":
		return "OFF", true
	}
	return "", false
}

// QuoteLiteral renders value as a single SQL string literal. Quotes are doubled
// rather than backslash-escaped so it holds under NO_BACKSLASH_ESCAPES too.
func QuoteLiteral(value string) string {
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `''`)
	return fmt.Sprintf("'%s'", escaped)
}

func expandByteSuffix(value string) (string, bool) {
	// Quantity parses a bare "Gi" as zero, so require a leading digit rather
	// than turning a mangled value into a silent 0.
	if value == "" || value[0] < '0' || value[0] > '9' {
		return "", false
	}

	q, err := resource.ParseQuantity(strings.ToUpper(value) + "i")
	if err != nil {
		return "", false
	}

	return strconv.FormatInt(q.Value(), 10), true
}
