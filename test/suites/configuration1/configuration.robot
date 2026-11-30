*** Settings ***
Documentation       Tests for configuration changes

Resource            ../../resources/common.resource
Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource
Resource            ../../resources/oc.resource
Library             ../../resources/journalctl.py

Suite Setup         Setup
Suite Teardown      Teardown

Test Tags           restart    slow


*** Variables ***
${CURSOR}                           ${EMPTY}    # The journal cursor before restarting MicroShift
${BAD_LOG_LEVEL}                    SEPARATOR=\n
...                                 ---
...                                 debugging:
...                                 \ \ logLevel: unknown-value
${DEBUG_LOG_LEVEL}                  SEPARATOR=\n
...                                 ---
...                                 debugging:
...                                 \ \ logLevel: debug
${AUDIT_PROFILE}                    SEPARATOR=\n
...                                 apiServer:
...                                 \ \ auditLog:
...                                 \ \ \ \ profile: WriteRequestBodies
${AUDIT_FLAGS}                      SEPARATOR=\n
...                                 apiServer:
...                                 \ \ auditLog:
...                                 \ \ \ \ maxFileSize: 1000
...                                 \ \ \ \ maxFiles: 1000
...                                 \ \ \ \ maxFileAge: 1000
${LVMS_DEFAULT}                     SEPARATOR=\n
...                                 storage: {}
${LVMS_DISABLED}                    SEPARATOR=\n
...                                 storage:
...                                 \ \ driver: "none"
${CSI_SNAPSHOT_DISABLED}            SEPARATOR=\n
...                                 storage:
...                                 \ \ optionalCsiComponents: [ none ]
${LVMS_CSI_SNAPSHOT_DISABLED}       SEPARATOR=\n
...                                 storage:
...                                 \ \ driver: "none"
...                                 \ \ optionalCsiComponents: [ none ]
${APISERVER_ETCD_CLIENT_CERT}       /var/lib/microshift/certs/etcd-signer/apiserver-etcd-client


*** Test Cases ***
MicroShift Starts Using Default Config
    [Documentation]    Default (example) config should not fail to be parsed
    ...    and prevent MicroShift from starting.
    [Tags]    default-config
    # Copy existing config.yaml as a drop-in because it has subjectAltNames
    # required by the `Restart MicroShift` keyword (sets up required kubeconfig).
    [Setup]    Run Keywords
    ...    Save Default MicroShift Config
    ...    AND
    ...    Command Should Work    mkdir -p /etc/microshift/config.d/
    ...    AND
    ...    Command Should Work    cp /etc/microshift/config.yaml /etc/microshift/config.d/00-ci.yaml
    ...    AND
    ...    Command Should Work    cp /etc/microshift/config.yaml.default /etc/microshift/config.yaml

    Restart MicroShift

    [Teardown]    Run Keywords
    ...    Restore Default MicroShift Config
    ...    AND
    ...    Command Should Work    rm -f /etc/microshift/config.d/00-ci.yaml
    ...    AND
    ...    Restart MicroShift

Unknown Log Level Produces Warning
    [Documentation]    Logs should warn that the log level setting is unknown
    Setup With Bad Log Level
    Pattern Should Appear In Log Output    ${CURSOR}    Unrecognized log level "unknown-value", defaulting to "Normal"

Debug Log Level Produces No Warning
    [Documentation]    Logs should not warn that the log level setting is unknown
    Setup With Debug Log Level
    Pattern Should Not Appear In Log Output    ${CURSOR}    Unrecognized log level "debug", defaulting to "Normal"

Known Audit Log Profile Produces No Warning
    [Documentation]    A recognized kube-apiserver audit log profile will not produce a message in logs
    ${cursor}=    Get Journal Cursor
    Apply Audit Config    ${AUDIT_PROFILE}
    Pattern Should Not Appear In Log Output    ${cursor}    unknown audit profile \\\\"WriteRequestBodies\\\\"
    [Teardown]    Restore Audit Config

Config Flags Are Logged in Audit Flags
    [Documentation]    Check that flags specified in the MicroShift audit config are passed to and logged by the
    ...    kube-apiserver. It is not essential that we test the kube-apiserver functionality as that is
    ...    already rigorously tested by upstream k8s and by OCP.
    ${cursor}=    Get Journal Cursor
    ${baseline}=    Set Variable    ${audit_baseline}
    ${value}=    Set Variable If
    ...    ($baseline["maxFileSize"], $baseline["maxFiles"], $baseline["maxFileAge"]) == (1000, 1000, 1000)
    ...    1001    1000
    ${config}=    Evaluate    $AUDIT_FLAGS.replace("1000", $value)
    Apply Audit Config    ${config}
    Pattern Should Appear In Log Output    ${cursor}    FLAG: --audit-log-maxsize=\"${value}\"
    Pattern Should Appear In Log Output    ${cursor}    FLAG: --audit-log-maxbackup=\"${value}\"
    Pattern Should Appear In Log Output    ${cursor}    FLAG: --audit-log-maxage=\"${value}\"
    [Teardown]    Restore Audit Config

Deploy MicroShift With LVMS By Default
    [Documentation]    Verify that LVMS and CSI snapshotting are deployed when config fields are null.
    [Setup]    Deploy Storage Config    ${LVMS_DEFAULT}
    LVMS Is Deployed
    CSI Snapshot Controller Is Deployed
    CSI Volume Group Snapshot Support Is Enabled
    [Teardown]    Remove Storage Drop In Config

LVMS Startup Removes Legacy TopoLVM Resources When Migration Is Pending
    [Documentation]    Simulate restoring data from before the cleanup and verify LVMS still deploys.
    [Setup]    Deploy Storage Config    ${LVMS_DEFAULT}
    Oc Create    configmap lvmd -n openshift-storage --from-literal=legacy=true
    TRY
        Oc Delete    configmap microshift-topolvm-legacy-cleanup -n kube-system --ignore-not-found
        Restart MicroShift
        ${legacy}=    Run With Kubeconfig    oc get -n openshift-storage configmap lvmd --ignore-not-found -o name
        Should Be Empty    ${legacy}
        LVMS Is Deployed
    FINALLY
        Oc Delete    configmap lvmd -n openshift-storage --ignore-not-found
    END
    [Teardown]    Remove Storage Drop In Config

Deploy MicroShift Without LVMS
    [Documentation]    Verify that LVMS is not deployed when storage.driver == none, and that CSI snapshotting
    ...    components are still deployed.
    [Setup]    Deploy Storage Config    ${LVMS_DISABLED}

    CSI Snapshot Controller Is Deployed
    # Reduce the default timeout to 2 minutes for a quicker failure
    Run Keyword And Expect Error    1 != 0
    ...    LVMS Is Deployed    timeout=${DEFAULT_WAIT_TIMEOUT}
    [Teardown]    Remove Storage Drop In Config

Deploy MicroShift Without CSI Snapshotter
    [Documentation]    Verify that only LVMS is deployed when .storage.optionalCsiComponents is an empty array.
    [Setup]    Deploy Storage Config    ${CSI_SNAPSHOT_DISABLED}

    LVMS Is Deployed
    # Reduce the default timeout to 2 minutes for a quicker failure
    Run Keyword And Expect Error    1 != 0
    ...    CSI Snapshot Controller Is Deployed    timeout=${DEFAULT_WAIT_TIMEOUT}

    [Teardown]    Remove Storage Drop In Config

Crio Uses Crun Runtime
    [Documentation]    Verify that crio uses crun as its default runtime

    ${runtime}=    Command Should Work    crictl info | jq -r '.runtimeHandlers[].name | select(. != null)'
    Should Contain    ${runtime}    crun

    ${stdout}    ${stderr}    ${rc}=    Command Execution    rpm -q microshift-low-latency
    IF    ${rc} == 0    Should Contain    ${runtime}    high-performance

Http Proxy Not Defined In Bootc Image
    [Documentation]    Verify that the http proxy environment variables are not defined
    ...    in the bootc image used to install the system.

    # Only run the check if the system is a bootc image
    ${is_bootc}=    Is System Bootc
    IF    ${is_bootc}    Check HTTP Proxy Env In Bootc Image


*** Keywords ***
Setup
    [Documentation]    Test suite setup
    Check Required Env Variables
    Login MicroShift Host
    Setup Kubeconfig    # for readiness checks
    Save Journal Cursor
    Command Should Work    test ! -e /etc/microshift/config.d/10-audit.yaml
    ${config}=    Show Config    effective
    VAR    ${audit_baseline}=    ${config}[apiServer][auditLog]    scope=SUITE

Teardown
    [Documentation]    Restart MicroShift to restore clean state after the last test
    ...    (per-test teardowns skip the restart), then clean up.
    Remove Drop In MicroShift Config    10-loglevel
    Remove Drop In MicroShift Config    10-storage
    Restart MicroShift
    Remove Kubeconfig
    Logout MicroShift Host

Save Journal Cursor
    [Documentation]
    ...    Save the journal cursor then restart MicroShift so we capture the
    ...    shutdown messages and startup messages.
    ${cursor}=    Get Journal Cursor
    VAR    ${CURSOR}=    ${cursor}    scope=SUITE

Setup With Bad Log Level
    [Documentation]    Set log level to an unknown value and restart
    Drop In MicroShift Config    ${BAD_LOG_LEVEL}    10-loglevel
    Restart MicroShift

Setup With Debug Log Level
    [Documentation]    Set log level to debug and restart
    Drop In MicroShift Config    ${DEBUG_LOG_LEVEL}    10-loglevel
    Restart MicroShift

Apply Audit Config
    [Documentation]    Apply only when the test config differs from the original audit settings.
    [Arguments]    ${config}
    ${parsed}=    Yaml Parse    ${config}
    VAR    ${audit}=    ${parsed}[apiServer][auditLog]
    ${fields}=    Evaluate
    ...    sorted("apiServer.auditLog." + key for key, value in ($audit.items() - $audit_baseline.items()))
    IF    not $fields    RETURN
    VAR    ${audit_drop_in}=    ${TRUE}    scope=TEST
    Drop In MicroShift Config Hot Reload    ${config}    10-audit    @{fields}
    VAR    @{audit_reload_fields}=    @{fields}    scope=TEST

Restore Audit Config
    [Documentation]    Restore applied settings, or just remove an attempted drop-in.
    ${attempted}=    Get Variable Value    \${audit_drop_in}    ${FALSE}
    IF    not $attempted    RETURN
    ${fields}=    Get Variable Value    \${audit_reload_fields}    ${EMPTY}
    IF    $fields
        Remove MicroShift Config Drop In Live    10-audit    @{fields}
    ELSE
        Remove Drop In MicroShift Config    10-audit
    END

Deploy Storage Config
    [Documentation]    Applies a storage ${config} to the exist MicroShift config, pushes it to the MicroShift host,
    ...    and restarts microshift.service
    [Arguments]    ${config}
    Cleanup MicroShift    opt='--keep-images'
    Drop In MicroShift Config    ${config}    10-storage
    Start MicroShift

Remove Storage Drop In Config
    [Documentation]    Remove the previously created drop-in config for storage
    Remove Drop In MicroShift Config    10-storage

LVMS Is Deployed
    [Documentation]    Wait for LVMS components to deploy
    [Arguments]    ${timeout}=5m
    Named Deployment Should Be Available    lvms-operator    openshift-storage    ${timeout}
    # Wait for vg-manager daemonset to exist before trying to "wait".
    # `oc wait` fails if the object doesn't exist.
    Wait Until Resource Exists    daemonset    vg-manager    openshift-storage    ${timeout}
    Named Daemonset Should Be Available    vg-manager    openshift-storage    ${timeout}

CSI Snapshot Controller Is Deployed
    [Documentation]    Wait for CSI snapshot controller to be deployed
    [Arguments]    ${timeout}=5m
    Named Deployment Should Be Available    csi-snapshot-controller    kube-system    ${timeout}

CSI Volume Group Snapshot Support Is Enabled
    [Documentation]    Verify the group snapshot APIs and controller feature gate are enabled
    Run With Kubeconfig    oc get crd volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io
    Run With Kubeconfig    oc get crd volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io
    Run With Kubeconfig    oc get crd volumegroupsnapshots.groupsnapshot.storage.k8s.io
    ${args}=    Oc Get JsonPath
    ...    deployment
    ...    kube-system
    ...    csi-snapshot-controller
    ...    .spec.template.spec.containers[0].args
    Should Contain    ${args}    --feature-gates=CSIVolumeGroupSnapshot=true

Check HTTP Proxy Env In Bootc Image
    [Documentation]    Check that the HTTP proxy environment variables are not defined
    ...    in the bootc image used to install the system.
    # Obtain the current bootc image reference
    ${bootc_image}=    Command Should Work    bootc status --json | jq -r .spec.image.image
    # Inspect the bootc image environment variables
    ${env_vars}=    Command Should Work
    ...    skopeo inspect --authfile /etc/crio/openshift-pull-secret --config docker://${bootc_image} | jq -r '.config.Env'

    # Verify that the environment variables are not defined
    ${env_var_lc}=    Convert To Lower Case    ${env_vars}
    Should Not Contain    ${env_var_lc}    http_proxy\=
    Should Not Contain    ${env_var_lc}    https_proxy\=
    Should Not Contain    ${env_var_lc}    no_proxy\=
