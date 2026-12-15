// Adds an instance to the ClusterSet as a new replica cluster.
//
// Run by mysqlsh in JavaScript mode, with a session to a member of the
// primary cluster. NewCreateReplica (scripts.go) puts a line in front of
// this file that defines params:
//   params.target          the new instance, host:port
//   params.targetURI       URI with credentials for params.target
//   params.clusterName     name of the new replica cluster
//   params.recoveryMethod  createReplicaCluster recoveryMethod

// advertisesExternalAddress reports whether the instance behind session s
// announces an external address (spec.mysql.expose.advertiseExternalAddress)
// as report_host. The operator's internal report_host is always
// <pod hostname>.<service>.<namespace>; an advertised address (an IP or a
// LoadBalancer hostname) never starts with the pod's hostname.
function advertisesExternalAddress(s) {
	var hosts = s.runSql('SELECT @@hostname, @@report_host').fetchOne();
	var hostname = hosts[0], reportHost = hosts[1];
	return !!reportHost && reportHost !== hostname && reportHost.indexOf(hostname + '.') !== 0;
}

var target = mysql.getClassicSession(params.targetURI);
var reportHost = target.runSql('SELECT @@report_host').fetchOne()[0];
var advertises = advertisesExternalAddress(target);
// The session is connected to a member of the primary cluster. The flag is
// set per cluster, so this member stands for the primary that
// createReplicaCluster checks against.
var primaryAdvertises = advertisesExternalAddress(session);

// createReplicaCluster creates the replica's Group Replication group
// and, without localAddress, defaults it to report_host. When the
// replica advertises its LoadBalancer address, Group Replication
// refuses to start with that ("There is no local IP address matching
// the one configured for the local node"). The replica's bootstrap
// persists its internal address in group_replication_local_address, so
// read it from the instance and pass it on. Instances that don't
// advertise an external address leave it empty, and the call is
// unchanged for them.
// The replica accepts connections before its bootstrap has persisted
// the local address, so when it advertises an external address, wait
// for the value instead of reading it once.
var localAddress = '';
for (var i = 0; i < 120; i++) {
	localAddress = target.runSql("SELECT COALESCE(@@global.group_replication_local_address, '')").fetchOne()[0];
	if (localAddress || !advertises) {
		break;
	}
	os.sleep(1);
}
target.close();

if (advertises && !localAddress) {
	throw new Error(params.target + ' advertises ' + reportHost + ' but has not set group_replication_local_address yet');
}

// Disable MySQL Shell's connectivity checks when either side advertises
// an external address. The pre-flight check in createReplicaCluster
// connects the new replica to the primary cluster's primary, and back,
// at report_host and also at the Group Replication localAddress whenever
// the two differ. With advertiseExternalAddress, report_host is the pod's
// LoadBalancer address but localAddress must stay the internal name,
// because Group Replication only accepts a localAddress that is a local
// IP. The internal name can't be resolved from the other site, so the
// check always fails across sites, even though ClusterSet only uses
// report_host between clusters. When neither side advertises, report_host
// and localAddress are the same, so the check stays on: it is the only
// early test of the primary-to-replica direction and of the SSL setup.
// The option is set for this mysqlsh session only.
if (advertises || primaryAdvertises) {
	shell.options['dba.connectivityChecks'] = false;
}

var opts = {recoveryMethod: params.recoveryMethod, manualStartOnBoot: true};
if (localAddress) {
	opts.localAddress = localAddress;
}
dba.getCluster().getClusterSet().createReplicaCluster(params.target, params.clusterName, opts);
