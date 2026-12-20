package workspace

import "testing"

func TestParseLinuxMountInfoReason(t *testing.T) {
	sample := "" +
		"26 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" +
		"41 26 0:39 / /mnt/nfs-share rw,relatime - nfs4 10.0.0.5:/export rw\n" +
		"42 26 0:40 / /mnt/nfs-share/local-bind rw,relatime - ext4 /dev/sdb1 rw\n" +
		"43 26 0:41 / /home/dev/My\\040Cloud rw,nosuid - fuse.s3fs s3fs rw\n" +
		"44 26 0:42 / /home/dev/gcs rw,nosuid - fuse.gcsfuse bucket rw\n" +
		"45 26 0:43 / /srv/smb rw,nosuid - cifs //fileserver/team rw\n" +
		"46 26 0:44 / /srv/ssh rw,nosuid - fuse.sshfs user@host:/data rw\n"

	cases := []struct {
		path string
		want string
	}{
		{"/home/dev/repo", ""},
		{"/mnt/nfs-share/proj", "network_share"},
		{"/mnt/nfs-share/local-bind/proj", ""}, // longest-prefix nested local ext4 overrides parent nfs4
		{"/home/dev/My Cloud/proj", "cloud_files"},
		{"/home/dev/gcs/proj", "cloud_files"},
		{"/srv/smb/proj", "network_share"},
		{"/srv/ssh/proj", "network_share"},
	}
	for _, tc := range cases {
		if got := parseLinuxMountInfoReason(sample, tc.path); got != tc.want {
			t.Errorf("parseLinuxMountInfoReason(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}
