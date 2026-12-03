package machineset

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/coreos/stream-metadata-go/stream"
	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
	"github.com/openshift/ci-tools/pkg/clusterinit/installconfig"
	"github.com/openshift/ci-tools/pkg/clusterinit/types"
	awstypes "github.com/openshift/ci-tools/pkg/clusterinit/types/aws"
)

func TestGenerateManifests(t *testing.T) {
	tests := []struct {
		name           string
		ci             *clusterinstall.ClusterInstall
		subnets        *ec2.DescribeSubnetsOutput
		securityGroups *ec2.DescribeSecurityGroupsOutput
		wantManifests  map[string][]any
		wantErr        error
	}{
		{
			name: "Infra and worker profile in different AZ",
			ci: &clusterinstall.ClusterInstall{
				Onboard: clusterinstall.Onboard{
					MachineSet: clusterinstall.MachineSet{
						AWS: awstypes.MachineSet{
							Profiles: map[string]awstypes.MachineSetProfile{
								"worker": {
									Architectures: map[string][]string{
										types.ArchAMD64: {"us-east-1a"},
									},
									MachineAutoscaler: new(true),
								},
								"infra": {
									Architectures: map[string][]string{
										types.ArchAMD64: {"us-east-1b"},
									},
								},
							},
						},
					},
				},
				InstallConfig: installconfig.InstallConfig{
					Platform: installconfig.Platform{
						AWS: &installconfig.AWSPlatform{
							Region: "us-east-1",
						},
					},
				},
				CoreOSStream: stream.Stream{Architectures: map[string]stream.Arch{
					"aarch64": {Images: stream.Images{Aws: &stream.ReplicatedImage{Regions: map[string]stream.RegionImage{
						"us-east-1": {Image: "ami-aarch64"},
					}}}},
					"x86_64": {Images: stream.Images{Aws: &stream.ReplicatedImage{Regions: map[string]stream.RegionImage{
						"us-east-1": {Image: "ami-x8664"},
					}}}},
				}},
			},
			subnets: &ec2.DescribeSubnetsOutput{
				Subnets: []ec2types.Subnet{
					{SubnetId: new("subnet-12345"), AvailabilityZone: new("us-east-1a")},
					{SubnetId: new("subnet-67890"), AvailabilityZone: new("us-east-1b")},
				},
			},
			securityGroups: &ec2.DescribeSecurityGroupsOutput{
				SecurityGroups: []ec2types.SecurityGroup{
					{GroupId: new("sg-12345"), GroupName: new("test-sg")},
				},
			},
			wantManifests: map[string][]any{
				"worker-amd64.yaml": {
					map[string]any{
						"apiVersion": "machine.openshift.io/v1beta1",
						"kind":       "MachineSet",
						"metadata": map[string]any{
							"labels": map[string]any{
								"machine.openshift.io/cluster-api-cluster": "",
							},
							"name":      "-worker-amd64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"selector": map[string]any{
								"matchLabels": map[string]any{
									"machine.openshift.io/cluster-api-cluster":    "",
									"machine.openshift.io/cluster-api-machineset": "-worker-amd64-us-east-1a",
								},
							},
							"template": map[string]any{
								"metadata": map[string]any{
									"labels": map[string]any{
										"machine.openshift.io/cluster-api-cluster":      "",
										"machine.openshift.io/cluster-api-machine-role": "worker",
										"machine.openshift.io/cluster-api-machine-type": "worker",
										"machine.openshift.io/cluster-api-machineset":   "-worker-amd64-us-east-1a",
									},
								},
								"spec": map[string]any{
									"metadata": map[string]any{
										"labels": map[string]any{
											"node-role.kubernetes.io":        "worker",
											"node-role.kubernetes.io/worker": "",
										},
									},
									"providerSpec": map[string]any{
										"value": map[string]any{
											"credentialsSecret": map[string]any{
												"name": "aws-cloud-credentials",
											},
											"metadata": map[string]any{
												"creationTimestamp": nil,
											},
											"metadataServiceOptions": map[string]any{},
											"userDataSecret": map[string]any{
												"name": "worker-user-data",
											},
											"ami": map[string]any{
												"id": "ami-x8664",
											},
											"tags": []any{
												map[string]any{
													"name":  "kubernetes.io/cluster/",
													"value": "owned",
												},
											},
											"securityGroups": []any{
												map[string]any{
													"filters": []any{
														map[string]any{
															"name": "tag:Name",
															"values": []any{
																"test-sg",
															},
														},
													},
												},
											},
											"blockDevices": []any{
												map[string]any{
													"ebs": map[string]any{
														"volumeType": "gp3",
														"encrypted":  true,
														"iops":       0,
														"kmsKey": map[string]any{
															"arn": "",
														},
														"volumeSize": 120,
													},
												},
											},
											"deviceIndex": 0,
											"iamInstanceProfile": map[string]any{
												"id": "-worker-profile",
											},
											"instanceType": ec2types.InstanceType("m6a.4xlarge"),
											"kind":         "AWSMachineProviderConfig",
											"publicIp":     true,
											"apiVersion":   "machine.openshift.io/v1beta1",
											"subnet": map[string]any{
												"id": "subnet-12345",
											},
											"placement": map[string]any{
												"availabilityZone": "us-east-1a",
												"region":           "us-east-1",
											},
										},
									},
								},
							},
						},
					},
					map[string]any{
						"apiVersion": "autoscaling.openshift.io/v1beta1",
						"kind":       "MachineAutoscaler",
						"metadata": map[string]any{
							"name":      "-worker-amd64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"maxReplicas": 5,
							"minReplicas": 0,
							"scaleTargetRef": map[string]any{
								"apiVersion": "machine.openshift.io/v1beta1",
								"kind":       "MachineSet",
								"name":       "-worker-amd64-us-east-1a",
							},
						},
					},
				},
				"infra-amd64.yaml": {
					map[string]any{
						"apiVersion": "machine.openshift.io/v1beta1",
						"kind":       "MachineSet",
						"metadata": map[string]any{
							"labels": map[string]any{
								"machine.openshift.io/cluster-api-cluster": "",
							},
							"name":      "-infra-amd64-us-east-1b",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"selector": map[string]any{
								"matchLabels": map[string]any{
									"machine.openshift.io/cluster-api-cluster":    "",
									"machine.openshift.io/cluster-api-machineset": "-infra-amd64-us-east-1b",
								},
							},
							"template": map[string]any{
								"metadata": map[string]any{
									"labels": map[string]any{
										"machine.openshift.io/cluster-api-cluster":      "",
										"machine.openshift.io/cluster-api-machine-role": "infra",
										"machine.openshift.io/cluster-api-machine-type": "infra",
										"machine.openshift.io/cluster-api-machineset":   "-infra-amd64-us-east-1b",
									},
								},
								"spec": map[string]any{
									"providerSpec": map[string]any{
										"value": map[string]any{
											"metadataServiceOptions": map[string]any{},
											"placement": map[string]any{
												"availabilityZone": "us-east-1b",
												"region":           "us-east-1",
											},
											"securityGroups": []any{
												map[string]any{
													"filters": []any{
														map[string]any{
															"values": []any{
																"test-sg",
															},
															"name": "tag:Name",
														},
													},
												},
											},
											"subnet": map[string]any{
												"id": "subnet-12345",
											},
											"tags": []any{
												map[string]any{
													"name":  "kubernetes.io/cluster/",
													"value": "owned",
												},
											},
											"metadata": map[string]any{
												"creationTimestamp": nil,
											},
											"blockDevices": []any{
												map[string]any{
													"ebs": map[string]any{
														"kmsKey": map[string]any{
															"arn": "",
														},
														"volumeSize": 120,
														"volumeType": "gp3",
														"encrypted":  true,
														"iops":       0,
													},
												},
											},
											"credentialsSecret": map[string]any{
												"name": "aws-cloud-credentials",
											},
											"iamInstanceProfile": map[string]any{
												"id": "-worker-profile",
											},
											"instanceType": ec2types.InstanceType("m6a.4xlarge"),
											"publicIp":     true,
											"userDataSecret": map[string]any{
												"name": "worker-user-data",
											},
											"apiVersion":  "machine.openshift.io/v1beta1",
											"deviceIndex": 0,
											"kind":        "AWSMachineProviderConfig",
											"ami": map[string]any{
												"id": "ami-x8664",
											},
										},
									},
									"metadata": map[string]any{
										"labels": map[string]any{
											"node-role.kubernetes.io":       "infra",
											"node-role.kubernetes.io/infra": "",
										},
									},
									"taints": []any{
										map[string]any{
											"effect": "NoSchedule",
											"key":    "node-role.kubernetes.io/infra",
										},
									},
								},
							},
						},
					},
					map[string]any{
						"kind": "MachineAutoscaler",
						"metadata": map[string]any{
							"name":      "-infra-amd64-us-east-1b",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"maxReplicas": 5,
							"minReplicas": 0,
							"scaleTargetRef": map[string]any{
								"name":       "-infra-amd64-us-east-1b",
								"apiVersion": "machine.openshift.io/v1beta1",
								"kind":       "MachineSet",
							},
						},
						"apiVersion": "autoscaling.openshift.io/v1beta1",
					},
				},
			},
		},
		{
			name: "No config, defaults everything",
			ci: &clusterinstall.ClusterInstall{
				Onboard: clusterinstall.Onboard{
					MachineSet: clusterinstall.MachineSet{
						AWS: awstypes.MachineSet{},
					},
				},
				InstallConfig: installconfig.InstallConfig{
					Compute: []installconfig.MachinePool{
						{Platform: installconfig.MachinePoolPlatform{AWS: &installconfig.AWSMachinePool{Zones: []string{"us-east-1a"}}}},
					},
					Platform: installconfig.Platform{
						AWS: &installconfig.AWSPlatform{
							Region: "us-east-1",
						},
					},
				},
				CoreOSStream: stream.Stream{Architectures: map[string]stream.Arch{
					"aarch64": {Images: stream.Images{Aws: &stream.ReplicatedImage{Regions: map[string]stream.RegionImage{
						"us-east-1": {Image: "ami-aarch64"},
					}}}},
					"x86_64": {Images: stream.Images{Aws: &stream.ReplicatedImage{Regions: map[string]stream.RegionImage{
						"us-east-1": {Image: "ami-x8664"},
					}}}},
				}},
			},
			subnets: &ec2.DescribeSubnetsOutput{
				Subnets: []ec2types.Subnet{
					{SubnetId: new("subnet-12345"), AvailabilityZone: new("us-east-1a")},
				},
			},
			securityGroups: &ec2.DescribeSecurityGroupsOutput{
				SecurityGroups: []ec2types.SecurityGroup{
					{GroupId: new("sg-12345"), GroupName: new("test-sg")},
				},
			},
			wantManifests: map[string][]any{
				"infra-aarch64.yaml": {
					map[string]any{
						"apiVersion": "machine.openshift.io/v1beta1",
						"kind":       "MachineSet",
						"metadata": map[string]any{
							"labels": map[string]any{
								"machine.openshift.io/cluster-api-cluster": "",
							},
							"name":      "-infra-aarch64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"selector": map[string]any{
								"matchLabels": map[string]any{
									"machine.openshift.io/cluster-api-cluster":    "",
									"machine.openshift.io/cluster-api-machineset": "-infra-aarch64-us-east-1a",
								},
							},
							"template": map[string]any{
								"metadata": map[string]any{
									"labels": map[string]any{
										"machine.openshift.io/cluster-api-cluster":      "",
										"machine.openshift.io/cluster-api-machine-role": "infra",
										"machine.openshift.io/cluster-api-machine-type": "infra",
										"machine.openshift.io/cluster-api-machineset":   "-infra-aarch64-us-east-1a",
									},
								},
								"spec": map[string]any{
									"metadata": map[string]any{
										"labels": map[string]any{
											"node-role.kubernetes.io":       "infra",
											"node-role.kubernetes.io/infra": "",
										},
									},
									"providerSpec": map[string]any{
										"value": map[string]any{
											"placement": map[string]any{
												"availabilityZone": "us-east-1a",
												"region":           "us-east-1",
											},
											"tags": []any{
												map[string]any{
													"value": "owned",
													"name":  "kubernetes.io/cluster/",
												},
											},
											"apiVersion": "machine.openshift.io/v1beta1",
											"iamInstanceProfile": map[string]any{
												"id": "-worker-profile",
											},
											"instanceType": ec2types.InstanceType("m6g.4xlarge"),
											"deviceIndex":  0,
											"publicIp":     true,
											"userDataSecret": map[string]any{
												"name": "worker-user-data",
											},
											"metadataServiceOptions": map[string]any{},
											"blockDevices": []any{
												map[string]any{
													"ebs": map[string]any{
														"kmsKey": map[string]any{
															"arn": "",
														},
														"volumeSize": 120,
														"volumeType": "gp3",
														"encrypted":  true,
														"iops":       0,
													},
												},
											},
											"credentialsSecret": map[string]any{
												"name": "aws-cloud-credentials",
											},
											"kind": "AWSMachineProviderConfig",
											"metadata": map[string]any{
												"creationTimestamp": nil,
											},
											"securityGroups": []any{
												map[string]any{
													"filters": []any{
														map[string]any{
															"name": "tag:Name",
															"values": []any{
																"test-sg",
															},
														},
													},
												},
											},
											"subnet": map[string]any{
												"id": "subnet-12345",
											},
											"ami": map[string]any{
												"id": "ami-aarch64",
											},
										},
									},
									"taints": []any{
										map[string]any{
											"effect": "NoSchedule",
											"key":    "node-role.kubernetes.io/infra",
										},
									},
								},
							},
						},
					},
					map[string]any{
						"apiVersion": "autoscaling.openshift.io/v1beta1",
						"kind":       "MachineAutoscaler",
						"metadata": map[string]any{
							"name":      "-infra-aarch64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"minReplicas": 0,
							"scaleTargetRef": map[string]any{
								"apiVersion": "machine.openshift.io/v1beta1",
								"kind":       "MachineSet",
								"name":       "-infra-aarch64-us-east-1a",
							},
							"maxReplicas": 5,
						},
					},
				},
				"infra-amd64.yaml": {
					map[string]any{
						"apiVersion": "machine.openshift.io/v1beta1",
						"kind":       "MachineSet",
						"metadata": map[string]any{
							"name":      "-infra-amd64-us-east-1a",
							"namespace": "openshift-machine-api",
							"labels": map[string]any{
								"machine.openshift.io/cluster-api-cluster": "",
							},
						},
						"spec": map[string]any{
							"selector": map[string]any{
								"matchLabels": map[string]any{
									"machine.openshift.io/cluster-api-cluster":    "",
									"machine.openshift.io/cluster-api-machineset": "-infra-amd64-us-east-1a",
								},
							},
							"template": map[string]any{
								"spec": map[string]any{
									"metadata": map[string]any{
										"labels": map[string]any{
											"node-role.kubernetes.io/infra": "",
											"node-role.kubernetes.io":       "infra",
										},
									},
									"providerSpec": map[string]any{
										"value": map[string]any{
											"ami": map[string]any{
												"id": "ami-x8664",
											},
											"kind": "AWSMachineProviderConfig",
											"metadata": map[string]any{
												"creationTimestamp": nil,
											},
											"userDataSecret": map[string]any{
												"name": "worker-user-data",
											},
											"credentialsSecret": map[string]any{
												"name": "aws-cloud-credentials",
											},
											"securityGroups": []any{
												map[string]any{
													"filters": []any{
														map[string]any{
															"name": "tag:Name",
															"values": []any{
																"test-sg",
															},
														},
													},
												},
											},
											"apiVersion": "machine.openshift.io/v1beta1",
											"blockDevices": []any{
												map[string]any{
													"ebs": map[string]any{
														"kmsKey": map[string]any{
															"arn": "",
														},
														"volumeSize": 120,
														"volumeType": "gp3",
														"encrypted":  true,
														"iops":       0,
													},
												},
											},
											"deviceIndex": 0,
											"iamInstanceProfile": map[string]any{
												"id": "-worker-profile",
											},
											"metadataServiceOptions": map[string]any{},
											"placement": map[string]any{
												"availabilityZone": "us-east-1a",
												"region":           "us-east-1",
											},
											"subnet": map[string]any{
												"id": "subnet-12345",
											},
											"instanceType": ec2types.InstanceType("m6a.4xlarge"),
											"publicIp":     true,
											"tags": []any{
												map[string]any{
													"name":  "kubernetes.io/cluster/",
													"value": "owned",
												},
											},
										},
									},
									"taints": []any{
										map[string]any{
											"effect": "NoSchedule",
											"key":    "node-role.kubernetes.io/infra",
										},
									},
								},
								"metadata": map[string]any{
									"labels": map[string]any{
										"machine.openshift.io/cluster-api-cluster":      "",
										"machine.openshift.io/cluster-api-machine-role": "infra",
										"machine.openshift.io/cluster-api-machine-type": "infra",
										"machine.openshift.io/cluster-api-machineset":   "-infra-amd64-us-east-1a",
									},
								},
							},
						},
					},
					map[string]any{
						"metadata": map[string]any{
							"name":      "-infra-amd64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"maxReplicas": 5,
							"minReplicas": 0,
							"scaleTargetRef": map[string]any{
								"apiVersion": "machine.openshift.io/v1beta1",
								"kind":       "MachineSet",
								"name":       "-infra-amd64-us-east-1a",
							},
						},
						"apiVersion": "autoscaling.openshift.io/v1beta1",
						"kind":       "MachineAutoscaler",
					},
				},
				"worker-aarch64.yaml": {
					map[string]any{
						"spec": map[string]any{
							"selector": map[string]any{
								"matchLabels": map[string]any{
									"machine.openshift.io/cluster-api-machineset": "-worker-aarch64-us-east-1a",
									"machine.openshift.io/cluster-api-cluster":    "",
								},
							},
							"template": map[string]any{
								"metadata": map[string]any{
									"labels": map[string]any{
										"machine.openshift.io/cluster-api-cluster":      "",
										"machine.openshift.io/cluster-api-machine-role": "worker",
										"machine.openshift.io/cluster-api-machine-type": "worker",
										"machine.openshift.io/cluster-api-machineset":   "-worker-aarch64-us-east-1a",
									},
								},
								"spec": map[string]any{
									"metadata": map[string]any{
										"labels": map[string]any{
											"node-role.kubernetes.io/worker": "",
											"node-role.kubernetes.io":        "worker",
										},
									},
									"providerSpec": map[string]any{
										"value": map[string]any{
											"ami": map[string]any{
												"id": "ami-aarch64",
											},
											"apiVersion": "machine.openshift.io/v1beta1",
											"credentialsSecret": map[string]any{
												"name": "aws-cloud-credentials",
											},
											"instanceType": ec2types.InstanceType("m6g.4xlarge"),
											"placement": map[string]any{
												"availabilityZone": "us-east-1a",
												"region":           "us-east-1",
											},
											"tags": []any{
												map[string]any{
													"name":  "kubernetes.io/cluster/",
													"value": "owned",
												},
											},
											"kind": "AWSMachineProviderConfig",
											"metadata": map[string]any{
												"creationTimestamp": nil,
											},
											"securityGroups": []any{
												map[string]any{
													"filters": []any{
														map[string]any{
															"values": []any{
																"test-sg",
															},
															"name": "tag:Name",
														},
													},
												},
											},
											"deviceIndex":            0,
											"metadataServiceOptions": map[string]any{},
											"publicIp":               true,
											"blockDevices": []any{
												map[string]any{
													"ebs": map[string]any{
														"encrypted": true,
														"iops":      0,
														"kmsKey": map[string]any{
															"arn": "",
														},
														"volumeSize": 120,
														"volumeType": "gp3",
													},
												},
											},
											"iamInstanceProfile": map[string]any{
												"id": "-worker-profile",
											},
											"subnet": map[string]any{
												"id": "subnet-12345",
											},
											"userDataSecret": map[string]any{
												"name": "worker-user-data",
											},
										},
									},
								},
							},
						},
						"apiVersion": "machine.openshift.io/v1beta1",
						"kind":       "MachineSet",
						"metadata": map[string]any{
							"labels": map[string]any{
								"machine.openshift.io/cluster-api-cluster": "",
							},
							"name":      "-worker-aarch64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
					},
					map[string]any{
						"apiVersion": "autoscaling.openshift.io/v1beta1",
						"kind":       "MachineAutoscaler",
						"metadata": map[string]any{
							"name":      "-worker-aarch64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"maxReplicas": 5,
							"minReplicas": 0,
							"scaleTargetRef": map[string]any{
								"apiVersion": "machine.openshift.io/v1beta1",
								"kind":       "MachineSet",
								"name":       "-worker-aarch64-us-east-1a",
							},
						},
					},
				},
				"worker-amd64.yaml": {
					map[string]any{
						"kind": "MachineSet",
						"metadata": map[string]any{
							"labels": map[string]any{
								"machine.openshift.io/cluster-api-cluster": "",
							},
							"name":      "-worker-amd64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
						"spec": map[string]any{
							"selector": map[string]any{
								"matchLabels": map[string]any{
									"machine.openshift.io/cluster-api-cluster":    "",
									"machine.openshift.io/cluster-api-machineset": "-worker-amd64-us-east-1a",
								},
							},
							"template": map[string]any{
								"metadata": map[string]any{
									"labels": map[string]any{
										"machine.openshift.io/cluster-api-machine-type": "worker",
										"machine.openshift.io/cluster-api-machineset":   "-worker-amd64-us-east-1a",
										"machine.openshift.io/cluster-api-cluster":      "",
										"machine.openshift.io/cluster-api-machine-role": "worker",
									},
								},
								"spec": map[string]any{
									"metadata": map[string]any{
										"labels": map[string]any{
											"node-role.kubernetes.io":        "worker",
											"node-role.kubernetes.io/worker": "",
										},
									},
									"providerSpec": map[string]any{
										"value": map[string]any{
											"publicIp": true,
											"tags": []any{
												map[string]any{
													"name":  "kubernetes.io/cluster/",
													"value": "owned",
												},
											},
											"blockDevices": []any{
												map[string]any{
													"ebs": map[string]any{
														"encrypted": true,
														"iops":      0,
														"kmsKey": map[string]any{
															"arn": "",
														},
														"volumeSize": 120,
														"volumeType": "gp3",
													},
												},
											},
											"deviceIndex": 0,
											"securityGroups": []any{
												map[string]any{
													"filters": []any{
														map[string]any{
															"name": "tag:Name",
															"values": []any{
																"test-sg",
															},
														},
													},
												},
											},
											"subnet": map[string]any{
												"id": "subnet-12345",
											},
											"ami": map[string]any{
												"id": "ami-x8664",
											},
											"credentialsSecret": map[string]any{
												"name": "aws-cloud-credentials",
											},
											"instanceType":           ec2types.InstanceType("m6a.4xlarge"),
											"metadataServiceOptions": map[string]any{},
											"placement": map[string]any{
												"availabilityZone": "us-east-1a",
												"region":           "us-east-1",
											},
											"userDataSecret": map[string]any{
												"name": "worker-user-data",
											},
											"apiVersion": "machine.openshift.io/v1beta1",
											"iamInstanceProfile": map[string]any{
												"id": "-worker-profile",
											},
											"kind": "AWSMachineProviderConfig",
											"metadata": map[string]any{
												"creationTimestamp": nil,
											},
										},
									},
								},
							},
						},
						"apiVersion": "machine.openshift.io/v1beta1",
					},
					map[string]any{
						"spec": map[string]any{
							"maxReplicas": 5,
							"minReplicas": 0,
							"scaleTargetRef": map[string]any{
								"name":       "-worker-amd64-us-east-1a",
								"apiVersion": "machine.openshift.io/v1beta1",
								"kind":       "MachineSet",
							},
						},
						"apiVersion": "autoscaling.openshift.io/v1beta1",
						"kind":       "MachineAutoscaler",
						"metadata": map[string]any{
							"name":      "-worker-amd64-us-east-1a",
							"namespace": "openshift-machine-api",
						},
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := NewAWSProvider(awstypes.EC2ClientGetterFunc(func(context.Context) (awstypes.EC2Client, error) {
				return &awstypes.FakeEC2Client{
					Subnets:        tc.subnets,
					SecurityGroups: tc.securityGroups,
				}, nil
			}))

			manifests, err := provider.GenerateManifests(context.TODO(), logrus.NewEntry(logrus.StandardLogger()), tc.ci)

			if err != nil && tc.wantErr == nil {
				t.Fatalf("want err nil but got: %v", err)
			}
			if err == nil && tc.wantErr != nil {
				t.Fatalf("want err %v but nil", tc.wantErr)
			}
			if err != nil && tc.wantErr != nil {
				if tc.wantErr.Error() != err.Error() {
					t.Fatalf("expect error %q but got %q", tc.wantErr.Error(), err.Error())
				}
				return
			}

			if diff := cmp.Diff(tc.wantManifests, manifests); diff != "" {
				t.Errorf("manifests differs:\n%s", diff)
			}
		})
	}
}
