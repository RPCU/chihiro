// Form submissions, YAML preview, delete confirmation, and initialization.

// failWithReason throws what the server said, for the user to see.
async function failWithReason(response) {
    const data = await response.json().catch(() => ({}));
    throw new Error(data.error || `HTTP ${response.status}`);
}

// collectCreateClusterPayload reads the create form into the request
// body shared by both the create and preview endpoints. It validates the
// inputs (showing the errors inline, see create-form.js) and returns null
// if anything is invalid.
function collectCreateClusterPayload() {
    if (!checkCreateForm()) return null;

    const name = document.getElementById('clusterName').value.trim();
    const version = document.getElementById('clusterVersion').value;
    const controlPlaneReplicas = parseInt(document.getElementById('clusterControlPlaneReplicas').value, 10);
    const groups = (isAdmin ? adminGroupList() : selectedGroupList()).join(',');
    const workerGroups = collectWorkerGroups('create');

    // Collect dynamic template parameters
    const parameters = {};
    const builtins = { version: document.getElementById('clusterVersion').value || '' };
    clusterParameters.forEach(p => {
        const el = document.getElementById('param_' + p.key);
        if (p.type === 'boolean') {
            // Always send the explicit on/off state for booleans.
            parameters[p.key] = (el ? el.checked : (p.default === 'true')) ? 'true' : 'false';
        } else if (el && el.tagName === 'SELECT' && el.value) {
            // Selects always send the user's chosen value.
            parameters[p.key] = el.value;
        } else if (p.default && /\{\{\s*chihiro\.\w+\s*\}\}/.test(p.default)) {
            // Auto-resolved params send the resolved value when no
            // explicit selection was made (e.g. text inputs).
            parameters[p.key] = resolveParameterValue(p.default, builtins);
        } else if (el && el.value) {
            parameters[p.key] = el.value;
        } else if (p.default) {
            parameters[p.key] = p.default;
        }
    });

    return { name, version, controlPlaneReplicas, groups, workerGroups, parameters };
}

// previewClusterYaml renders the manifest that would be applied and shows
// it in a read-only modal. It does not create anything.
function previewClusterYaml(triggerBtn) {
    const payload = collectCreateClusterPayload();
    if (!payload) return;

    setButtonLoading(triggerBtn, true, 'Rendering…');

    fetch('/api/clusters/preview', {
        method: 'POST',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload)
    })
    .then(response => response.json().then(data => {
        if (!response.ok) {
            throw new Error(data.error || 'Failed to render preview');
        }
        return data;
    }))
    .then(data => {
        document.getElementById('previewYamlContent').textContent = data.yaml || '';
        showModal('previewYamlModalOverlay');
    })
    .catch(error => {
        console.error('Error rendering preview:', error);
        showCreateError('Could not render the preview: ' + error.message);
    })
    .finally(() => {
        setButtonLoading(triggerBtn, false);
    });
}

function closePreviewYamlModal() {
    hideModal('previewYamlModalOverlay');
}

function copyPreviewYaml(btn) {
    const text = document.getElementById('previewYamlContent').textContent || '';
    navigator.clipboard.writeText(text).then(() => {
        const original = btn.innerHTML;
        btn.innerHTML = '<span class="material-symbols-outlined" style="font-size: 1.1rem; margin-right: 4px;">check</span>Copied';
        setTimeout(() => { btn.innerHTML = original; }, 1500);
    }).catch(err => {
        console.error('Failed to copy YAML:', err);
        showToast('Failed to copy to clipboard', 'error');
    });
}

function confirmDelete(btn) {
    if (!deleteClusterData || btn.dataset.loading) return;
    const { name } = deleteClusterData;

    setButtonLoading(btn, true, 'Deleting…');

    fetch(`/api/clusters/${deleteClusterData.name}`, {
        method: 'DELETE',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ namespace: deleteClusterData.namespace })
    })
    .then(response => {
        if (response.ok) {
            closeDeleteModal();
            if (DETAIL_VIEW) {
                window.location.href = '/';
                return;
            }
            showToast(`Cluster "${name}" is being deleted.`, 'success');
            loadClusters(); // Refresh clusters
        } else {
            return failWithReason(response);
        }
    })
    .catch(error => {
        console.error('Error deleting cluster:', error);
        showToast('The cluster was not deleted: ' + error.message, 'error');
    })
    .finally(() => {
        setButtonLoading(btn, false);
    });
}

// Initialize everything when page loads
document.addEventListener('DOMContentLoaded', function() {
    setupDetailView();
    loadUserInfo().then(() => {
        loadVersions();
        loadUserGroups();
        loadUserPermissions();
        loadClusterParameters();
        loadWorkerGroupFields();
        loadEditableFields();
        loadConfig();
        connectWebSocket();
        loadClusters();
        startAutoRefresh(); // Start periodic refresh as fallback
    });
});

// Clean up when page unloads
window.addEventListener('beforeunload', function() {
    stopAutoRefresh();
    if (ws) {
        ws.close();
    }
});

// Form submit handlers

document.getElementById('deleteForm').addEventListener('submit', e => {
    e.preventDefault();
    confirmDelete(document.getElementById('deleteConfirmButton'));
});

document.getElementById('createClusterForm').addEventListener('submit', function(e) {
    e.preventDefault();

    const payload = collectCreateClusterPayload();
    if (!payload) return;

    const submitBtn = e.submitter || this.querySelector('button[type=submit]');
    hideCreateError();
    setButtonLoading(submitBtn, true, 'Creating…');

    fetch('/api/clusters', {
        method: 'POST',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload)
    })
    .then(response => {
        if (response.ok) {
            closeCreateModal();
            loadClusters(); // Refresh clusters
            showToast(`Cluster "${payload.name}" is being created. It appears as Provisioning until it's ready.`, 'success');
        } else {
            return failWithReason(response);
        }
    })
    .catch(error => {
        console.error('Error creating cluster:', error);
        showCreateError('The cluster was not created: ' + error.message);
    })
    .finally(() => {
        setButtonLoading(submitBtn, false);
    });
});

document.getElementById('editGroupsForm').addEventListener('submit', function(e) {
    e.preventDefault();

    if (!editClusterData) return;

    let groups = '';
    if (isAdmin) {
        groups = document.getElementById('editClusterGroupsText').value;
    } else {
        // Get selected groups (user's groups only)
        const selectedOptions = Array.from(document.getElementById('editClusterGroups').selectedOptions);
        const selectedUserGroups = selectedOptions.map(option => option.value);

        // Preserve groups the user doesn't belong to
        const currentGroupsList = editClusterData.currentGroups.split(',').filter(g => g.trim());
        const groupsNotOwned = currentGroupsList.filter(g => !userGroups.includes(g));

        // Combine: user's selected groups + groups user doesn't own (preserved)
        const allGroups = [...selectedUserGroups, ...groupsNotOwned];
        groups = allGroups.join(',');
    }

    // Non-admin users must select at least one of their own groups
    if (!isAdmin) {
        const selectedOptions = Array.from(document.getElementById('editClusterGroups').selectedOptions);
        if (selectedOptions.length === 0) {
            showToast('You must assign at least one of your groups to the cluster', 'error');
            return;
        }
    }

    const submitBtn = e.submitter;
    setButtonLoading(submitBtn, true, 'Saving…');

    fetch(`/api/clusters/${editClusterData.name}/groups`, {
        method: 'PUT',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            namespace: editClusterData.namespace,
            groups: groups
        })
    })
    .then(response => {
        if (response.ok) {
            closeEditGroupsModal();
            loadClusters(); // Refresh clusters
        } else {
            return failWithReason(response);
        }
    })
    .catch(error => {
        console.error('Error updating groups:', error);
        showToast('Failed to update groups: ' + error.message, 'error');
    })
    .finally(() => {
        setButtonLoading(submitBtn, false);
    });
});

document.getElementById('editWorkerGroupsForm').addEventListener('submit', function(e) {
    e.preventDefault();

    if (!editNodesData) return;

    // A group without a name would be left out, which deletes it.
    const problem = workerRowsError(workerGroupRows('editWorkerGroupsList'));
    if (problem) {
        showToast(problem, 'error');
        return;
    }
    const workerGroups = collectWorkerGroups('edit');

    const submitBtn = e.submitter;
    setButtonLoading(submitBtn, true, 'Saving…');

    fetch(`/api/clusters/${editNodesData.name}/worker-groups`, {
        method: 'PUT',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            namespace: editNodesData.namespace,
            workerGroups: workerGroups
        })
    })
    .then(response => {
        if (response.ok) {
            closeEditWorkerGroupsModal();
            loadClusters(); // Refresh clusters
        } else {
            return failWithReason(response);
        }
    })
    .catch(error => {
        console.error('Error updating worker groups:', error);
        showToast('Failed to update worker groups: ' + error.message, 'error');
    })
    .finally(() => {
        setButtonLoading(submitBtn, false);
    });
});

document.getElementById('editControlPlaneForm').addEventListener('submit', function(e) {
    e.preventDefault();

    if (!editControlPlaneData) return;

    const replicas = parseInt(document.getElementById('editClusterControlPlane').value);

    if (isNaN(replicas) || replicas < 1) {
        showToast('Control plane replicas must be at least 1', 'error');
        return;
    }

    const submitBtn = e.submitter;
    setButtonLoading(submitBtn, true, 'Saving…');

    fetch(`/api/clusters/${editControlPlaneData.name}/control-plane`, {
        method: 'PUT',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            namespace: editControlPlaneData.namespace,
            controlPlaneReplicas: replicas
        })
    })
    .then(response => {
        if (response.ok) {
            closeEditControlPlaneModal();
            loadClusters();
        } else {
            return failWithReason(response);
        }
    })
    .catch(error => {
        console.error('Error updating control plane replicas:', error);
        showToast('Failed to update control plane replicas: ' + error.message, 'error');
    })
    .finally(() => {
        setButtonLoading(submitBtn, false);
    });
});

document.getElementById('editVersionForm').addEventListener('submit', function(e) {
    e.preventDefault();

    if (!editVersionData) return;

    const newVersion = document.getElementById('editClusterVersion').value;

    if (!newVersion) {
        showToast('Please select a version to upgrade to', 'error');
        return;
    }

    // Double-check that the selected version is newer
    if (compareVersions(newVersion, editVersionData.currentVersion) <= 0) {
        showToast('Selected version must be newer than the current version', 'error');
        return;
    }

    const submitBtn = e.submitter;
    setButtonLoading(submitBtn, true, 'Upgrading…');

    fetch(`/api/clusters/${editVersionData.name}/version`, {
        method: 'PUT',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            namespace: editVersionData.namespace,
            version: newVersion
        })
    })
    .then(response => {
        if (response.ok) {
            closeEditVersionModal();
            loadClusters(); // Refresh clusters
        } else {
            return failWithReason(response);
        }
    })
    .catch(error => {
        console.error('Error updating version:', error);
        showToast('Failed to update cluster version: ' + error.message, 'error');
    })
    .finally(() => {
        setButtonLoading(submitBtn, false);
    });
});

document.getElementById('editParameterForm').addEventListener('submit', function(e) {
    e.preventDefault();
    if (!editParameterData) return;

    const input = document.getElementById('editParameterInput');
    let value;
    if (editParameterData.type === 'boolean') {
        value = input.checked ? 'true' : 'false';
    } else {
        value = input.value;
    }

    const submitBtn = e.submitter;
    setButtonLoading(submitBtn, true, 'Saving…');

    const url = `/api/clusters/${encodeURIComponent(editParameterData.name)}/parameter`
        + `?namespace=${encodeURIComponent(editParameterData.namespace)}`;
    fetch(url, {
        method: 'PUT',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            namespace: editParameterData.namespace,
            key: editParameterData.key,
            value: value
        })
    })
    .then(response => {
        if (response.ok) {
            closeEditParameterModal();
            loadClusters();
        } else {
            return failWithReason(response);
        }
    })
    .catch(error => {
        console.error('Error updating parameter:', error);
        showToast('Failed to update parameter: ' + error.message, 'error');
    })
    .finally(() => {
        setButtonLoading(submitBtn, false);
    });
});
