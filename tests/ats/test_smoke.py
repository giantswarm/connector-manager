"""ATS smoke for the connector-manager chart.

app-test-suite (ATS >= 1.0) installs the packaged chart on the job's kind
cluster with `helm upgrade --install --wait` (tests/test-values.yaml, the
namespace from .ats/main.yaml) and runs this file with `pytest -m smoke`: the
cluster is reachable and the chart's Deployment is ready with the image the
branch build pushed. The tools themselves are tested against a real API
server by the Go tests (make test-envtest).
"""

import logging
import os
from typing import List

import pykube
import pytest
from pytest_helm_charts.clusters import Cluster
from pytest_helm_charts.k8s.deployment import wait_for_deployments_to_run

logger = logging.getLogger(__name__)

# ATS sets ATS_RELEASE_NAMESPACE; the fallback is app-tests-deploy-namespace in
# .ats/main.yaml. ATS names the release after the chart, so the chart's
# fullname is the bare chart name.
NAMESPACE = os.environ.get("ATS_RELEASE_NAMESPACE", "agent-platform")
DEPLOYMENT = "connector-manager"
TIMEOUT = 300


@pytest.mark.smoke
def test_api_working(kube_cluster: Cluster) -> None:
    """The kind cluster ATS runs against is reachable."""
    assert kube_cluster.kube_client is not None
    assert len(pykube.Node.objects(kube_cluster.kube_client)) >= 1


@pytest.mark.smoke
def test_deployment_ready(kube_cluster: Cluster) -> None:
    """The chart's Deployment reaches its desired replica count."""
    deployments: List[pykube.Deployment] = wait_for_deployments_to_run(
        kube_cluster.kube_client, [DEPLOYMENT], NAMESPACE, TIMEOUT
    )
    assert len(deployments) == 1
    for d in deployments:
        assert int(d.obj["status"].get("readyReplicas", 0)) == int(d.obj["spec"]["replicas"])
        logger.info("Deployment %s/%s is ready (%s replicas)", NAMESPACE, d.name, d.obj["spec"]["replicas"])
