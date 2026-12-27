// The page has no inline handlers: its policy (Content-Security-Policy) refuses
// them, so markup someone slips in cannot run anything. An element names what it
// does instead: data-click="openTerminal" data-args='["name","namespace"]'.
// Only the actions below can be named.

const ACTIONS = {
    addCreateWorkerGroup: () => {
        addCreateWorkerGroup(defaultWorkerGroupValues());
        onCreateFieldInput('workers');
    },
    addEditWorkerGroup: () => addEditWorkerGroup(),
    clearFilters: () => {
        document.getElementById('clusterSearch').value = '';
        setClusterFilter({ text: '', status: 'all' });
    },
    closeDeleteModal: () => closeDeleteModal(),
    closeEditControlPlaneModal: () => closeEditControlPlaneModal(),
    closeEditGroupsModal: () => closeEditGroupsModal(),
    closeEditParameterModal: () => closeEditParameterModal(),
    closeEditVersionModal: () => closeEditVersionModal(),
    closeEditWorkerGroupsModal: () => closeEditWorkerGroupsModal(),
    closePreviewYamlModal: () => closePreviewYamlModal(),
    closeTerminal: () => closeTerminal(),
    connectTerminal: () => connectTerminal(),
    copyPreviewYaml: el => copyPreviewYaml(el),
    copyText: (el, text) => copyText(text, el),
    downloadKubeconfig: (el, name, namespace) => downloadKubeconfig(name, namespace),
    filterStatus: (el, status) => setClusterFilter({ status }),
    filterText: el => setClusterFilter({ text: el.value }),
    loadClusterPageData: el => loadClusterPageData(el),
    onDeleteNameInput: () => onDeleteNameInput(),
    onCreateFieldInput: (el, field) => onCreateFieldInput(field),
    openCreateModal: () => openCreateModal(),
    openDeleteModal: (el, ...args) => openDeleteModal(...args),
    openEditControlPlaneModal: (el, ...args) => openEditControlPlaneModal(...args),
    openEditGroupsModal: (el, ...args) => openEditGroupsModal(...args),
    openEditParameterModal: (el, ...args) => openEditParameterModal(...args),
    openEditVersionModal: (el, ...args) => openEditVersionModal(...args),
    openEditWorkerGroupsModal: (el, ...args) => openEditWorkerGroupsModal(...args),
    openTerminal: (el, name, namespace) => openTerminal(name, namespace),
    previewClusterYaml: el => previewClusterYaml(el),
    removeCreateWorkerGroup: (el, index) => removeCreateWorkerGroup(index),
    removeEditWorkerGroup: (el, index) => removeEditWorkerGroup(index),
    requestCloseCreateModal: () => requestCloseCreateModal(),
    stepControlPlane: (el, step) => stepControlPlane(step),
    toggleGroupChoice: (el, index) => toggleGroupChoice(index),
    toggleTheme: () => toggleTheme(),
    updateCreateSummary: () => updateCreateSummary(),
};

// onClick renders the attributes of an element that does something when clicked.
function onClick(action, ...args) {
    return `data-click="${action}" data-args="${escapeHtml(JSON.stringify(args))}"`;
}

for (const type of ['click', 'input', 'change']) {
    document.addEventListener(type, event => {
        const target = event.target instanceof Element ? event.target : null;
        // Read first: an action may redraw the elements around its target.
        const elements = [];
        for (let el = target?.closest(`[data-${type}]`); el; el = el.parentElement?.closest(`[data-${type}]`)) {
            elements.push(el);
        }
        for (const el of elements) {
            if (el.disabled) return;
            if (el.matches('a')) event.preventDefault();
            const action = el.getAttribute(`data-${type}`);
            if (Object.hasOwn(ACTIONS, action)) ACTIONS[action](el, ...JSON.parse(el.dataset.args || '[]'));
        }
    });
}
