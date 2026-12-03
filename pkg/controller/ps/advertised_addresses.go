package ps

import (
	"context"
	"strconv"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	apiv1 "github.com/percona/percona-server-mysql-operator/api/v1"
	"github.com/percona/percona-server-mysql-operator/pkg/k8s"
	"github.com/percona/percona-server-mysql-operator/pkg/mysql"
)

// reconcile the ConfigMap that maintains the mapping of MySQL pods -> per-pod LB addresses.
func (r *PerconaServerMySQLReconciler) reconcileAdvertisedAddresses(ctx context.Context, cr *apiv1.PerconaServerMySQL) error {
	if !cr.MySQLPerPodLoadBalancer() {
		return nil
	}

	exposer := mysql.Exposer(*cr)
	data := make(map[string]string, cr.Spec.MySQL.Size)
	for i := range int(cr.Spec.MySQL.Size) {
		svc := new(corev1.Service)
		nn := types.NamespacedName{Name: exposer.Name(strconv.Itoa(i)), Namespace: cr.Namespace}
		if err := r.Get(ctx, nn, svc); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return errors.Wrapf(err, "get service %s", nn.Name)
		}

		if addr := mysql.AdvertisedAddressFromService(svc); addr != "" {
			data[mysql.PodName(cr, i)] = addr
		}
	}

	cm := mysql.AdvertisedAddressesConfigMap(cr, data)
	if err := k8s.EnsureObjectWithHash(ctx, r.Client, cr, cm, r.Scheme); err != nil {
		return errors.Wrap(err, "ensure advertised addresses configmap")
	}

	return nil
}

// advertisedAddresses returns the pod name → advertised address map. A missing
// ConfigMap yields an empty map.
func (r *PerconaServerMySQLReconciler) advertisedAddresses(ctx context.Context, cr *apiv1.PerconaServerMySQL) (map[string]string, error) {
	cm := new(corev1.ConfigMap)
	nn := types.NamespacedName{Name: mysql.AdvertisedAddressesConfigMapName(cr), Namespace: cr.Namespace}
	if err := r.Get(ctx, nn, cm); err != nil {
		if k8serrors.IsNotFound(err) {
			return map[string]string{}, nil
		}
		return nil, errors.Wrap(err, "get advertised addresses configmap")
	}

	if cm.Data == nil {
		return map[string]string{}, nil
	}
	return cm.Data, nil
}
