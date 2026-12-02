*** Settings ***
Documentation       Tests related to how etcd is managed

Resource            ../../resources/common.resource
Resource            ../../resources/systemd.resource
Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource

Suite Setup         Setup
Suite Teardown      Teardown

Test Tags           etcd


*** Variables ***
${ETCD_SYSTEMD_UNIT}        microshift-etcd.scope
${ETCD_CA_CERT}             /var/lib/microshift/certs/etcd-signer/ca.crt
${ETCD_CLIENT_CERT}         /var/lib/microshift/certs/etcd-signer/apiserver-etcd-client/client.crt
${ETCD_CLIENT_KEY}          /var/lib/microshift/certs/etcd-signer/apiserver-etcd-client/client.key
${ETCD_ENDPOINT}            https://localhost:2379
${ETCDCTL_LOCAL_PATH}       ${EXECDIR}/../_output/bin/etcdctl
${ETCDCTL_BIN}              /tmp/etcdctl
${ETCDCTL_CMD}              ${ETCDCTL_BIN} --cacert=${ETCD_CA_CERT} --cert=${ETCD_CLIENT_CERT} --key=${ETCD_CLIENT_KEY} --endpoints=${ETCD_ENDPOINT}
${ETCD_RELOAD_DROP_IN}      ${EMPTY}


*** Test Cases ***
Etcd Database Defragment Manually
    [Documentation]    Verify that etcd database can be manually defragmented
    ...    using etcdctl and the database size does not grow.
    ...    Creates artificial fragmentation first to ensure defrag has
    ...    meaningful work to do regardless of the initial DB state
    ...    (e.g. after etcd storage version migration).
    [Setup]    Install Etcdctl
    Create Etcd Fragmentation
    ${size_before}=    Get Etcd Database Size
    Command Should Work    ${ETCDCTL_CMD} defrag
    ${size_after}=    Get Etcd Database Size
    Should Be True    ${size_after} <= ${size_before}
    ...    msg=DB size after defrag (${size_after}) should not exceed size before (${size_before})
    [Teardown]    Command Should Work    ${ETCDCTL_CMD} alarm disarm

Etcd Runs As Transient Systemd Scope Unit
    [Documentation]    Verify that etcd runs as a transient systemd scope unit
    ...    managed by MicroShift with the expected systemd wiring.
    Systemctl Check Service SubState    ${ETCD_SYSTEMD_UNIT}    running
    ${transient}=    Get Systemd Setting    ${ETCD_SYSTEMD_UNIT}    Transient
    Should Be Equal As Strings    ${transient}    yes
    ${pid}=    MicroShift Etcd Process ID
    Should Not Be Empty    ${pid}
    ${binds_to}=    Get Systemd Setting    ${ETCD_SYSTEMD_UNIT}    BindsTo
    Should Contain    ${binds_to}    microshift.service
    ${before}=    Get Systemd Setting    ${ETCD_SYSTEMD_UNIT}    Before
    Should Contain    ${before}    microshift.service

Etcd Scope Follows MicroShift Lifecycle
    [Documentation]    Verify that etcd stops with MicroShift and advertises the configured node address after restart.
    [Tags]    restart    slow
    TRY
        Stop MicroShift
        Wait Until Etcd Scope Is Inactive
    FINALLY
        Start MicroShift
    END
    Systemctl Check Service SubState    ${ETCD_SYSTEMD_UNIT}    running
    Install Etcdctl
    Command Should Work    ${ETCDCTL_CMD} endpoint health
    ${config}=    Show Config    effective
    VAR    ${ip}=    ${config.node.nodeIP}
    ${peer}=    Evaluate    "[" + $ip + "]" if ":" in $ip else $ip
    ${members}=    Command Should Work    ${ETCDCTL_CMD} member list
    Should Contain    ${members}    https://${peer}:2380

Etcd MemoryHigh Reloads Without Restarting MicroShift
    [Documentation]    Reload a finite etcd memory limit and restore the original limit without restarting MicroShift.
    ...    On the default unlimited configuration, removing the override must restore unlimited MemoryHigh.
    [Tags]    configuration    slow
    [Setup]    Capture Etcd Reload Baseline
    VAR    ${current}=    ${ETCD_RELOAD_BASELINE}[memory_high]
    ${limit_mb}=    Evaluate    256 if $current == "infinity" else max(256, int($current) // (1024 * 1024) + 128)
    Apply Etcd Memory Limit    ${limit_mb}
    ${expected}=    Evaluate    str($limit_mb * 1024 * 1024)
    Expect MemoryHigh    ${expected}
    ${etcd_pid}=    MicroShift Etcd Process ID
    Should Not Be Empty    ${etcd_pid}
    Should Not Be Equal    ${etcd_pid}    ${ETCD_RELOAD_BASELINE}[etcd_pid]
    MicroShift Is Ready
    [Teardown]    Restore Etcd Memory Limit


*** Keywords ***
Setup
    [Documentation]    Test suite setup
    Check Required Env Variables
    Login MicroShift Host
    Setup Kubeconfig    # for readiness checks

Teardown
    [Documentation]    Test suite teardown
    Logout MicroShift Host
    Remove Kubeconfig

Expect MemoryHigh
    [Documentation]    Verify that the MemoryHigh setting for etcd matches the expected value
    [Arguments]    ${expected}
    ${actual}=    Get Systemd Setting    ${ETCD_SYSTEMD_UNIT}    MemoryHigh
    # Using integer comparison is complicated here because sometimes
    # the returned or expected value is 'infinity'.
    Should Be Equal    ${expected}    ${actual}

Capture Etcd Reload Baseline
    [Documentation]    Record the running scope's memory limit and PID before editing config.
    Systemctl Check Service SubState    ${ETCD_SYSTEMD_UNIT}    running
    ${memory_high}=    Get Systemd Setting    ${ETCD_SYSTEMD_UNIT}    MemoryHigh
    ${etcd_pid}=    MicroShift Etcd Process ID
    Should Not Be Empty    ${etcd_pid}
    VAR    &{ETCD_RELOAD_BASELINE}=
    ...    memory_high=${memory_high}
    ...    etcd_pid=${etcd_pid}
    ...    scope=TEST

Apply Etcd Memory Limit
    [Documentation]    Set a new memory limit and wait for the reload to apply.
    [Arguments]    ${limit_mb}
    ${config}=    Catenate    SEPARATOR=\n
    ...    etcd:
    ...    \ \ memoryLimitMB: ${limit_mb}
    ${suffix}=    Generate Random String    8    [LOWER][NUMBERS]
    VAR    ${ETCD_RELOAD_DROP_IN}=    99-etcd-memory-reload-${suffix}    scope=TEST
    Drop In MicroShift Config Hot Reload    ${config}    ${ETCD_RELOAD_DROP_IN}    etcd.memoryLimitMB

Restore Etcd Memory Limit
    [Documentation]    Remove the test drop-in and confirm the original memory limit returned live.
    IF    not $ETCD_RELOAD_DROP_IN    RETURN
    ${event}    ${_}=    Remove MicroShift Config Drop In Live    ${ETCD_RELOAD_DROP_IN}
    IF    $event is None    RETURN
    Expect MemoryHigh    ${ETCD_RELOAD_BASELINE}[memory_high]
    MicroShift Is Ready

Etcd Scope Is Inactive
    [Documentation]    Check that the etcd scope unit is not active.
    ...    Transient scopes disappear when stopped, so is-active returns
    ...    "inactive" or an error.
    ${stdout}    ${rc}=    Execute Command
    ...    systemctl is-active ${ETCD_SYSTEMD_UNIT}
    ...    sudo=True    return_rc=True
    Should Match Regexp    ${stdout.strip()}    ^inactive$

Wait Until Etcd Scope Is Inactive
    [Documentation]    Wait for the etcd scope to become inactive
    Wait Until Keyword Succeeds    30x    5s
    ...    Etcd Scope Is Inactive

Install Etcdctl
    [Documentation]    Upload the pre-staged etcdctl binary to the remote host.
    ...    The binary is pre-downloaded with checksum verification by scripts/fetch_tools.sh.
    Put File    ${ETCDCTL_LOCAL_PATH}    ${ETCDCTL_BIN}

Create Etcd Fragmentation
    [Documentation]    Create artificial fragmentation in the etcd database by
    ...    writing and then deleting a set of keys. The deleted keys leave
    ...    dead space that defrag can reclaim, ensuring the defrag test
    ...    works even when the DB starts fully compacted.
    FOR    ${i}    IN RANGE    100
        Command Should Work    ${ETCDCTL_CMD} put /defrag-test/key-${i} "$(head -c 1024 /dev/urandom | base64 -w0)"
    END
    FOR    ${i}    IN RANGE    100
        Command Should Work    ${ETCDCTL_CMD} del /defrag-test/key-${i}
    END
    ${output}=    Command Should Work    ${ETCDCTL_CMD} endpoint status --write-out\=json
    ${revision}=    Command Should Work
    ...    printf '%s' '${output}' | python3 -c "import sys,json; print(json.load(sys.stdin)[0]['Status']['header']['revision'])"
    Command Should Work    ${ETCDCTL_CMD} compact ${revision}

Get Etcd Database Size
    [Documentation]    Return the current etcd database size in bytes
    ${output}=    Command Should Work    ${ETCDCTL_CMD} endpoint status --write-out\=json
    ${size}=    Command Should Work
    ...    printf '%s' '${output}' | python3 -c "import sys,json; print(json.load(sys.stdin)[0]['Status']['dbSize'])"
    RETURN    ${size}
