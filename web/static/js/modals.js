// Modal open/close functions for all dashboard modals.

// What had the focus before each open modal, to give it back.
const modalOpeners = {};

function showModal(id) {
    const overlay = document.getElementById(id);
    modalOpeners[id] = document.activeElement;
    overlay.style.display = 'flex';
    const fields = Array.from(overlay.querySelectorAll('input, select, button')).filter(el => el.offsetParent && !el.disabled);
    const first = fields.find(el => el.tagName !== 'BUTTON') || fields[0];
    if (first) first.focus();
}

function hideModal(id) {
    document.getElementById(id).style.display = 'none';
    // A live update may have redrawn the button that opened it.
    if (modalOpeners[id] && modalOpeners[id].isConnected) modalOpeners[id].focus();
    delete modalOpeners[id];
}

// closeModal closes one the way its Cancel button does.
function closeModal(overlay) {
    const close = {
        createModalOverlay: requestCloseCreateModal,
        previewYamlModalOverlay: closePreviewYamlModal,
        editGroupsModalOverlay: closeEditGroupsModal,
        editWorkerGroupsModalOverlay: closeEditWorkerGroupsModal,
        editControlPlaneModalOverlay: closeEditControlPlaneModal,
        editVersionModalOverlay: closeEditVersionModal,
        editParameterModalOverlay: closeEditParameterModal,
        deleteModalOverlay: closeDeleteModal,
    }[overlay.id];
    if (close) close();
}

function openCreateModal() {
    resetCreateFormState();
    showModal('createModalOverlay');
    loadLimitsInfo(); // Live quota check
    renderDynamicParameters();

    // Re-render dynamic parameters when the cluster name changes so
    // parameter defaults embedding {{ chihiro.name }} stay resolved.
    const nameInput = document.getElementById('clusterName');
    if (nameInput && !nameInput._rerenderWired) {
        nameInput.addEventListener('input', renderDynamicParameters);
        nameInput._rerenderWired = true;
    }

    // Initialize worker groups editor with one default group seeded
    // from the schema defaults.
    document.getElementById('createWorkerGroups').innerHTML = '';
    createGroupIndex = 0;
    addCreateWorkerGroup(defaultWorkerGroupValues());

    // Admins may assign any group (free text); others pick among their own.
    document.getElementById('groupsSection').style.display = isAdmin ? 'none' : 'block';
    document.getElementById('groupsTextSection').style.display = isAdmin ? 'block' : 'none';
    renderGroupChoiceChips();
    renderAdminGroupPreview();

    // Skip the Options step when no parameter is configured.
    const hasOptions = (clusterParameters || []).length > 0;
    document.getElementById('createOptionsSection').hidden = !hasOptions;
    document.getElementById('accessStep').textContent = hasOptions ? '4' : '3';

    // Preselect the newest version: most clusters want it.
    const versionSelect = document.getElementById('clusterVersion');
    if (versionSelect && !versionSelect.value && availableVersions.length > 0) {
        versionSelect.value = availableVersions.slice().sort(compareVersions).pop();
        renderDynamicParameters();
    }

    updateCreateSummary();
    setTimeout(() => nameInput && nameInput.focus(), 50);
}

function closeCreateModal() {
    hideModal('createModalOverlay');
    document.getElementById('createClusterForm').reset();
    Array.from(document.getElementById('clusterGroups').options).forEach(o => { o.selected = false; });
    resetCreateFormState();
}

function openEditGroupsModal(name, namespace, currentGroups) {
    editClusterData = { name, namespace, currentGroups };
    document.getElementById('editClusterName').textContent = name;

    if (isAdmin) {
        document.getElementById('editGroupsSection').style.display = 'none';
        document.getElementById('editGroupsTextSection').style.display = 'block';
        document.getElementById('editClusterGroupsText').value = currentGroups;
    } else {
        document.getElementById('editGroupsSection').style.display = 'block';
        document.getElementById('editGroupsTextSection').style.display = 'none';

        // Set current selections - only for groups the user belongs to
        const select = document.getElementById('editClusterGroups');
        const currentGroupsList = currentGroups.split(',').filter(g => g.trim());
        Array.from(select.options).forEach(option => {
            // Only pre-select groups the user belongs to
            option.selected = currentGroupsList.includes(option.value) && userGroups.includes(option.value);
        });
    }
    showModal('editGroupsModalOverlay');
}

function closeEditGroupsModal() {
    hideModal('editGroupsModalOverlay');
    editClusterData = null;
}

function openEditWorkerGroupsModal(name, namespace) {
    editNodesData = { name, namespace };
    document.getElementById('editWorkerGroupsClusterName').textContent = name;

    // Find the cluster to get current worker groups
    const cluster = currentClustersList.find(c => c.name === name && c.namespace === namespace);
    const groups = (cluster && cluster.workerGroups) ? cluster.workerGroups : [];

    const container = document.getElementById('editWorkerGroupsList');
    container.innerHTML = '';
    editGroupIndex = 0;
    if (groups.length === 0) {
        addEditWorkerGroup(defaultWorkerGroupValues());
    } else {
        groups.forEach(g => addEditWorkerGroup(g));
    }

    showModal('editWorkerGroupsModalOverlay');

    // Load limits info
    fetch('/api/limits', { credentials: 'include' })
        .then(r => r.json())
        .then(data => {
            const el = document.getElementById('editWorkerGroupsLimitsInfo');
            if (data.maxTotalNodes > 0) {
                el.textContent = `Available: ${data.availableNodes} nodes | Max: ${data.maxTotalNodes} nodes (${data.currentTotalNodes} in use)`;
            } else {
                el.textContent = 'No node limits configured';
            }
        })
        .catch(() => {
            document.getElementById('editWorkerGroupsLimitsInfo').textContent = '';
        });
}

function closeEditWorkerGroupsModal() {
    hideModal('editWorkerGroupsModalOverlay');
    editNodesData = null;
}

function openEditControlPlaneModal(name, namespace, currentReplicas) {
    editControlPlaneData = { name, namespace };
    document.getElementById('editControlPlaneClusterName').textContent = name;

    const input = document.getElementById('editClusterControlPlane');
    const cfg = editableFields['controlplanereplicas'] || {};
    const min = (cfg.min != null) ? cfg.min : 1;
    input.min = min;
    if (cfg.max != null) {
        input.max = cfg.max;
    } else {
        input.removeAttribute('max');
    }
    input.value = currentReplicas;

    const hint = document.getElementById('editControlPlaneHint');
    hint.textContent = (cfg.max != null)
        ? `Allowed range: ${min}–${cfg.max} replicas`
        : `Minimum: ${min} replica${min === 1 ? '' : 's'}`;

    showModal('editControlPlaneModalOverlay');
}

function closeEditControlPlaneModal() {
    hideModal('editControlPlaneModalOverlay');
    editControlPlaneData = null;
}

function openEditVersionModal(name, namespace, currentVersion) {
    const cluster = currentClustersList.find(c => c.name === name && c.namespace === namespace);
    editVersionData = { name, namespace, currentVersion, cluster };
    document.getElementById('editVersionClusterName').textContent = name;

    // Populate dropdown with upgrade-only versions
    populateUpgradeVersions(currentVersion);
    // Clear any previous dependent-parameter preview.
    renderVersionDependents('');

    showModal('editVersionModalOverlay');
}

function closeEditVersionModal() {
    hideModal('editVersionModalOverlay');
    editVersionData = null;
}

function populateUpgradeVersions(currentVersion) {
    const select = document.getElementById('editClusterVersion');
    select.innerHTML = '<option value="">Select a version to upgrade to...</option>';

    // Filter versions to only show newer ones
    const upgradeVersions = availableVersions.filter(version => {
        return compareVersions(version, currentVersion) > 0;
    });

    if (upgradeVersions.length === 0) {
        select.innerHTML = '<option value="">No upgrade versions available</option>';
        select.disabled = true;
    } else {
        select.disabled = false;
        upgradeVersions.forEach(version => {
            const option = document.createElement('option');
            option.value = version;
            option.textContent = version;
            select.appendChild(option);
        });
    }

    // Refresh the dependent-parameter preview (e.g. node image) whenever
    // the selected target version changes.
    select.onchange = function() { renderVersionDependents(select.value); };
}

function openDeleteModal(name, namespace) {
    deleteClusterData = { name, namespace };
    document.getElementById('deleteClusterName').textContent = name;
    document.getElementById('deleteClusterNamespace').textContent = namespace;
    document.getElementById('deleteConfirmName').value = '';
    onDeleteNameInput();
    showModal('deleteModalOverlay');
}

// Deleting needs the name typed: it takes the whole cluster and what runs on it.
function onDeleteNameInput() {
    const typed = document.getElementById('deleteConfirmName').value.trim();
    document.getElementById('deleteConfirmButton').disabled = !deleteClusterData || typed !== deleteClusterData.name;
}

function closeDeleteModal() {
    hideModal('deleteModalOverlay');
    deleteClusterData = null;
}

// Close modals when clicking outside. The press must start there too: selecting
// text and letting go outside is not a click on the background.
document.querySelectorAll('.modal-overlay').forEach(overlay => {
    let pressed = false;
    overlay.addEventListener('mousedown', e => { pressed = e.target === overlay; });
    overlay.addEventListener('click', e => {
        if (pressed && e.target === overlay) closeModal(overlay);
    });
});
