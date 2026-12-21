# pylint: disable=R0902,R0903,R0913,R0917

import os
import pathlib


class Config:

    def __init__(self, git_clone_dir):
        self.paths = RCPaths(git_clone_dir)

    def _get_releases(self):
        # Retain existing legacy release resources after their periodic jobs retire.
        # ImageStreams and their access permissions have an independent lifecycle.
        releases = {'4.6', '4.7', '4.8', '4.9', '4.10', '4.11'}

        # Collect the 4.x and 5.x releases...
        for major in ('4', '5'):
            for name in self.paths.path_ci_operator_jobs_release.glob(f'openshift-release-release-{major}.*-periodics.yaml'):
                bn = os.path.splitext(os.path.basename(name))[0]  # e.g. openshift-release-release-4.4-periodics
                major_minor = bn.split('-')[-2]  # 4.4
                releases.add(major_minor)

        # Hardcoded releases to generate resources before periodics are established.
        # These can be removed once the corresponding periodics files exist.
        releases.add('4.23')
        releases.add('5.0')
        releases.add('5.1')
        releases.add('5.2')

        return sorted(releases)  # Glob does not provide any guarantees on ordering, so force an order by sorting.

    def _get_scos_releases(self):
        releases = []

        # SCOS support was introduced in 4.12
        for version in self.releases:
            if int(version.split('.')[1]) >= 12:
                releases.append(f'scos-{version}')

        releases.sort()  # Glob does provide any guarantees on ordering, so force an order by sorting.
        return releases
